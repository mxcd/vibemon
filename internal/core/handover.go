package core

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mxcd/vibemon/internal/model"
)

// The handover of accounts from a Mac to a server (plan D14, review round 1). A refresh token may
// have one refresher only, since Claude and ChatGPT rotate it on every refresh; so the Mac sends its
// accounts with their credentials, their usage history and their reserves to the server, and forgets
// exactly the accounts the server's receipt names as held. The Mac side runs under vault.lock (taken
// failing closed), each pooled ChatGPT login's refresh lock and each account's turn lock: nothing on
// the Mac refreshes or runs a handed-over login between the read and the forget. Claude Code's own
// login and ~/.codex are never handed over, and an unreadable keychain stops the handover.

// handoverVersion is the bundle's format: 2 carries a transfer id the receipt names.
const handoverVersion = 2

// The server's routes a handover uses.
const (
	HandoverPath       = "/api/v1/handover"
	HandoverStatusPath = "/api/v1/handover/status"
)

// handoverBundle is the wire form of a handover.
type handoverBundle struct {
	Version   int                `json:"version"`
	Transfer  string             `json:"transfer"`
	CreatedAt time.Time          `json:"createdAt"`
	Accounts  []handoverAccount  `json:"accounts"`
	History   []sample           `json:"history"`
	Reserves  map[string]float64 `json:"reserves,omitempty"`
}

type handoverAccount struct {
	Entry     *Account        `json:"entry"`
	CodexAuth json.RawMessage `json:"codexAuth,omitempty"`
}

// HandoverReceipt is what the server answers once its vault holds the accounts; the Mac forgets only
// what it names as held.
type HandoverReceipt struct {
	Transfer string                `json:"transfer"`
	Accounts []HandoverReceiptItem `json:"accounts"`
	Samples  int                   `json:"samples"`
	// The steps after the vault: they never undo it, and the Mac forgets the accounts either way.
	OwnershipError string `json:"ownershipError,omitempty"`
	HistoryError   string `json:"historyError,omitempty"`
	AuditError     string `json:"auditError,omitempty"`
}

// HandoverReceiptItem is one account the server's vault holds now; Kept when it held a newer login
// of it already and kept that one.
type HandoverReceiptItem struct {
	Key  string `json:"key"`
	Held bool   `json:"held"`
	Kept bool   `json:"kept,omitempty"`
}

// HandoverStatus answers which of the keys a caller asks about the server's vault holds.
type HandoverStatus struct {
	Held []string `json:"held"`
}

// ParseHandover reads a bundle as a server receives it.
func ParseHandover(raw []byte) (*model.Handover, error) {
	var bundle handoverBundle
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&bundle); err != nil {
		return nil, fmt.Errorf("handover: %w", err)
	}
	if bundle.Version != handoverVersion {
		return nil, fmt.Errorf("handover: version %d, this server reads %d", bundle.Version, handoverVersion)
	}
	if len(bundle.Transfer) < 16 || len(bundle.Transfer) > 64 {
		return nil, errors.New("handover: no transfer id")
	}
	handover := &model.Handover{Version: bundle.Version, Transfer: bundle.Transfer, CreatedAt: bundle.CreatedAt,
		History: modelSamples(bundle.History), Reserves: bundle.Reserves}
	seen := map[string]bool{}
	for _, account := range bundle.Accounts {
		if account.Entry == nil || account.Entry.UUID == "" {
			return nil, errors.New("handover: an account without its vault key")
		}
		if seen[account.Entry.UUID] {
			return nil, fmt.Errorf("handover: %s is in the bundle twice", account.Entry.UUID)
		}
		seen[account.Entry.UUID] = true
		entry, err := json.Marshal(account.Entry)
		if err != nil {
			return nil, err
		}
		handover.Accounts = append(handover.Accounts, model.HandoverAccount{Entry: entry, CodexAuth: account.CodexAuth})
	}
	return handover, nil
}

// ParseHandover reads a bundle as a server receives it (the package's ParseHandover, for the app's
// Pool).
func (s *Serve) ParseHandover(raw []byte) (*model.Handover, error) { return ParseHandover(raw) }

// ImportHandover files a handover's accounts into the server's vault as they came (no refresh, no
// call upstream) and writes each ChatGPT login into its Codex home. Under vault.lock, before anything
// is written, authorize sees every key and whether the vault holds it; one refusal refuses the whole
// bundle. A held login that is newer than the bundle's (a later expiry for Claude, a later
// last_refresh for ChatGPT) is kept: a retried handover never puts back a token the server has
// rotated since. The reserves of the bundle's accounts come along; nothing else is touched.
func (s *Serve) ImportHandover(handover *model.Handover, authorize Admit) (*model.HandoverFiling, error) {
	accounts := make([]*Account, 0, len(handover.Accounts))
	for _, imported := range handover.Accounts {
		var a Account
		if err := json.Unmarshal(imported.Entry, &a); err != nil {
			return nil, model.Invalid("handover: an account entry is not readable")
		}
		if err := checkHandedOver(&a, imported.CodexAuth); err != nil {
			return nil, model.Invalid(err.Error())
		}
		accounts = append(accounts, &a)
	}
	unlock, err := vaultLock(true)
	if err != nil {
		return nil, err
	}
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return nil, err
	}
	for _, a := range accounts {
		if err := authorize(a.UUID, v[a.UUID] != nil); err != nil {
			return nil, err
		}
	}
	filing := &model.HandoverFiling{Transfer: handover.Transfer}
	var codexOrder []string
	for i, a := range accounts {
		held := v[a.UUID]
		kept := false
		switch {
		case a.kind() == kindCodex && a.APIKey == "":
			// A newer login in the home counts only while the vault holds the account: a home whose
			// account was removed is no login of anybody's (review round 2, A).
			if kept, err = fileCodexLogin(a.Email, handover.Accounts[i].CodexAuth, held != nil); err != nil {
				return nil, err
			}
			codexOrder = append(codexOrder, a.UUID)
		case held != nil && held.OAuth.RefreshToken != "" && !held.NeedsReauth && held.OAuth.ExpiresAt > a.OAuth.ExpiresAt:
			kept = true
		}
		a.Transfer = handover.Transfer
		if kept && held != nil {
			held.Transfer = handover.Transfer
		} else {
			if held != nil && a.HeadlessToken == "" {
				a.HeadlessToken = held.HeadlessToken // a setup-token the server had stays with the account
			}
			v[a.UUID] = a
		}
		if held == nil {
			filing.New = append(filing.New, a.UUID)
		}
		filing.Accounts = append(filing.Accounts, model.HandoverFiled{Key: a.UUID, Kept: kept})
	}
	if err := saveVault(v); err != nil {
		return nil, err
	}
	reserves := map[string]float64{}
	for _, a := range accounts {
		if r, ok := handover.Reserves[a.UUID]; ok {
			reserves[a.UUID] = r
		}
	}
	if len(reserves) > 0 {
		if err := updatePrefs(func(p *prefs) error {
			for key, percent := range reserves {
				if err := p.setReserve(v, key, percent); err != nil {
					return err
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for _, key := range codexOrder {
		appendCodexOrder(key)
	}
	s.changedVault()
	return filing, nil
}

// HeldBy answers which of the keys the server's vault holds from the handover transfer: the entries
// that handover filed or kept and nothing since replaced (review round 2, C).
func (s *Serve) HeldBy(transfer string, keys []string) (map[string]bool, error) {
	v, err := loadVault()
	if err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, key := range keys {
		if a := v[key]; a != nil && transfer != "" && a.Transfer == transfer {
			held[key] = true
		}
	}
	return held, nil
}

// checkHandedOver refuses an entry a server must not file: a key that is no account's key (the auto
// slot), a key of another kind than its entry (an API key's prefix without a key, a Claude entry
// under a codex: key), and a ChatGPT login without its auth.json.
func checkHandedOver(a *Account, codexAuth []byte) error {
	key := a.UUID
	keyKind := strings.HasPrefix(key, "key:") || strings.HasPrefix(key, "codex:key:")
	switch {
	case key == autoSlot || strings.ContainsAny(key, "/\\\x00") || strings.TrimSpace(key) != key:
		return fmt.Errorf("handover: %q is no account's key", key)
	case a.APIKey != "":
		want := "key:" + a.Email
		if a.kind() == kindCodex {
			want = codexKey(want)
		}
		if key != want || !keyNameRE.MatchString(a.Email) {
			return fmt.Errorf("handover: %q is no API key's vault key", key)
		}
	case keyKind:
		return fmt.Errorf("handover: %q names an API key and carries none", key)
	case a.kind() == kindCodex:
		if key != codexKey(a.Email) || codexEmailOK(a.Email) != nil {
			return fmt.Errorf("handover: %q is no ChatGPT login's key", key)
		}
		if _, err := parseCodexAuth(".", codexAuth); err != nil {
			return fmt.Errorf("handover: the login of %s is not readable", a.Email)
		}
	case strings.HasPrefix(key, "codex:"):
		return fmt.Errorf("handover: %q is a ChatGPT key for a Claude account", key)
	case a.OAuth.AccessToken == "" && a.HeadlessToken == "":
		return fmt.Errorf("handover: %s carries no credential", a.Email)
	}
	return nil
}

// fileCodexLogin puts a ChatGPT login into its home on the server, atomically, as codex add
// --auth-stdin does for an existing home. Under one hold of the home's refresh lock it compares and
// writes (review round 2, E): when the vault holds the account and the home's login was refreshed
// later than the bundle's, the bundle's is spent and the home's is kept (kept true).
func fileCodexLogin(email string, raw []byte, vaultHolds bool) (kept bool, err error) {
	home := codexHome(email)
	if isOwnCodexHome(home) {
		return false, fmt.Errorf("%s is the interactive login (~/.codex) and is never written by vibemon", home)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return false, err
	}
	release, err := lockFile(filepath.Join(home, codexRefreshLock))
	if err != nil {
		return false, err
	}
	defer release()
	path := filepath.Join(home, "auth.json")
	if held, err := os.ReadFile(path); vaultHolds && err == nil && refreshedLater(held, raw) {
		return true, nil
	}
	if err := writeFileAtomic(path, raw, 0o600); err != nil {
		return false, err
	}
	linkConfig(home)
	return false, nil
}

// refreshedLater reports whether the held auth.json was refreshed after the incoming one.
func refreshedLater(held, incoming []byte) bool {
	var heldAuth, incomingAuth struct {
		LastRefresh time.Time `json:"last_refresh"`
	}
	if json.Unmarshal(held, &heldAuth) != nil || json.Unmarshal(incoming, &incomingAuth) != nil {
		return false
	}
	return heldAuth.LastRefresh.After(incomingAuth.LastRefresh)
}

const handoverUsage = "usage: vibemon handover --server <url> [--yes] [<email>...]   (VIBEMON_SERVER_KEY: an API key, scope write)"

// cmdHandover hands this Mac's accounts to a server: every account but Claude Code's login, or the
// ones named.
func cmdHandover(args []string) error {
	flags := flag.NewFlagSet("handover", flag.ContinueOnError)
	server := flags.String("server", os.Getenv("VIBEMON_SERVER"), "the server's URL, https://vibemon.example.com")
	yes := flags.Bool("yes", false, "hand over without asking")
	if err := flags.Parse(args); err != nil {
		return err
	}
	key := os.Getenv("VIBEMON_SERVER_KEY")
	if *server == "" || key == "" {
		return errors.New(handoverUsage)
	}
	base, err := serverURL(*server)
	if err != nil {
		return err
	}
	// A running menu bar app or vibemon proxy holds the auth proxy's port and its own copy of the
	// vault, which a poll could save back over the forget.
	if listener, err := net.Listen("tcp", proxyAddr()); err != nil {
		return fmt.Errorf("quit the menu bar app and any vibemon proxy first (%s is taken): they would save the handed-over accounts back", proxyAddr())
	} else {
		listener.Close()
	}
	// Ask first, holding nothing: an exec turn on these accounts would otherwise wait for the person at
	// the prompt (review round 3, finding 4). Then take the locks, read again and gather.
	listed, err := handoverList(flags.Args())
	if err != nil {
		return err
	}
	fmt.Printf("hand over to %s, which becomes their only refresher:\n", base)
	for _, a := range listed {
		fmt.Printf("  %-6s %s\n", a.kind(), a.Email)
	}
	fmt.Println("  no vibemon exec started by a build from before this one may run on them: those take no turn lock")
	if !*yes && !confirmed("this Mac forgets them once the server confirmed it holds them; go on? [y/N] ") {
		return errors.New("nothing handed over")
	}
	unlock, err := vaultLock(true)
	if err != nil {
		return fmt.Errorf("vault.lock: %w", err)
	}
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return err
	}
	bundle, releases, err := handoverOf(v, flags.Args())
	defer func() {
		for _, release := range releases {
			release()
		}
	}()
	if err != nil {
		return err
	}
	if !slices.Equal(accountKeys(listed), bundleKeysOf(bundle)) {
		return errors.New("the accounts changed while you answered; nothing handed over, run it again")
	}
	fmt.Printf("sending them with %d usage samples\n", len(bundle.History))
	held, sendErr := sendHandover(base, key, bundle)
	forgotten, forgetErr := forgetHandedOver(v, bundle, held)
	switch {
	case forgetErr != nil:
		return forgetErr
	case sendErr != nil && forgotten == 0:
		return fmt.Errorf("the server holds none of them, nothing was forgotten here: %w", sendErr)
	case sendErr != nil:
		return fmt.Errorf("the server holds %d of %d accounts, which this Mac forgot; the others stay here: %w", forgotten, len(bundle.Accounts), sendErr)
	}
	fmt.Printf("handed over %d accounts; this Mac no longer holds, uses or refreshes them\n", forgotten)
	return nil
}

// forgetHandedOver forgets the accounts the server holds: the vault entry and, for a pooled ChatGPT
// login, the home's auth.json, so no refresh token stays on the Mac (the home stays).
func forgetHandedOver(v Vault, bundle *handoverBundle, held map[string]bool) (int, error) {
	forgotten := 0
	for _, account := range bundle.Accounts {
		a := account.Entry
		if !held[a.UUID] {
			continue
		}
		if err := forget(v, a.UUID); err != nil {
			return forgotten, fmt.Errorf("the server holds %s, but forgetting it here failed, remove it with `vibemon remove %s`: %w", a.Email, a.Email, err)
		}
		if a.kind() == kindCodex && a.APIKey == "" {
			home := codexHome(a.Email)
			if err := os.Remove(filepath.Join(home, "auth.json")); err != nil && !errors.Is(err, fs.ErrNotExist) {
				return forgotten, fmt.Errorf("the server holds %s, but %s still holds its login, delete it: %w", a.Email, home, err)
			}
		}
		forgotten++
	}
	return forgotten, nil
}

// handoverOf gathers the accounts (all but Claude Code's login, or the emails named) with their
// locks (released by the caller): each account's turn lock, so no exec turn holds its login, and for
// a pooled ChatGPT login the home's refresh lock and its auth.json; the accounts' usage history and
// reserves. It stops when Claude Code's login cannot be read: then which account is its own is not
// known.
func handoverOf(v Vault, emails []string) (*handoverBundle, []func(), error) {
	own, err := claudeCodesOwn(v)
	if err != nil {
		return nil, nil, err
	}
	transfer := rand.Text()
	bundle := &handoverBundle{Version: handoverVersion, Transfer: transfer, CreatedAt: time.Now().UTC(), Reserves: map[string]float64{}}
	var releases []func()
	p := loadPrefs()
	keys := map[string]bool{}
	for _, a := range v.sorted() {
		if len(emails) > 0 && !slices.ContainsFunc(emails, func(e string) bool { return strings.EqualFold(e, a.Email) }) {
			continue
		}
		if own[a.UUID] {
			fmt.Printf("  kept: %s is Claude Code's own login on this Mac\n", a.Email)
			continue
		}
		release, err := noTurnRuns(a.UUID)
		if err != nil {
			return nil, releases, fmt.Errorf("%s: %w, or a process a turn left behind holds its lock (lsof %s names it); nothing was handed over, hand over once it ended",
				a.Email, err, turnLockPath(a.UUID))
		}
		releases = append(releases, release)
		account := handoverAccount{Entry: a}
		if a.kind() == kindCodex && a.APIKey == "" {
			home := codexHome(a.Email)
			if isOwnCodexHome(home) {
				continue
			}
			release, err := lockFile(filepath.Join(home, codexRefreshLock))
			if err != nil {
				return nil, releases, err
			}
			releases = append(releases, release)
			raw, err := os.ReadFile(filepath.Join(home, "auth.json"))
			if err != nil {
				return nil, releases, fmt.Errorf("the login of %s: %w", a.Email, err)
			}
			account.CodexAuth = raw
		}
		bundle.Accounts = append(bundle.Accounts, account)
		keys[a.UUID] = true
		if r := p.reserve(a.UUID); r > 0 {
			bundle.Reserves[a.UUID] = r
		}
	}
	if len(bundle.Accounts) == 0 {
		return nil, releases, errors.New("no account to hand over")
	}
	for _, s := range readHistory(time.Now().Add(-historyKeep)) {
		if keys[s.Account] {
			bundle.History = append(bundle.History, s)
		}
	}
	return bundle, releases, nil
}

// claudeCodesOwn is the vault keys of Claude Code's login on this Mac: the account whose token the
// keychain holds and the one ~/.claude.json names. No login at all is no error; a keychain that
// cannot be read is one (review round 1, finding 5).
func claudeCodesOwn(v Vault) (map[string]bool, error) {
	own := map[string]bool{}
	blob, err := readCCBlob()
	switch {
	case err != nil && (errors.Is(err, fs.ErrNotExist) || strings.Contains(err.Error(), "could not be found")):
	case err != nil:
		return nil, fmt.Errorf("Claude Code's login cannot be read, so which account is its own is not known; unlock the keychain and try again: %w", err)
	default:
		if raw, ok := blob[oauthKey]; ok {
			var o OAuth
			if json.Unmarshal(raw, &o) != nil {
				return nil, errors.New("Claude Code's login is not readable JSON; nothing handed over")
			}
			for key, a := range v {
				if (o.AccessToken != "" && a.OAuth.AccessToken == o.AccessToken) || (o.RefreshToken != "" && a.OAuth.RefreshToken == o.RefreshToken) {
					own[key] = true
				}
			}
		}
	}
	_, raw := readClaudeJSONIdentity()
	var id struct {
		AccountUUID string `json:"accountUuid"`
	}
	if json.Unmarshal(raw, &id) == nil && id.AccountUUID != "" && v[id.AccountUUID] != nil {
		own[id.AccountUUID] = true
	}
	return own, nil
}

// serverURL is the server's base URL: https, or http on a loopback host only, since the bundle
// carries every refresh token and the key every right (review round 1, finding 8).
func serverURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("%q is no server URL: https://vibemon.example.com", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("%s: plain http only to a loopback address; the credentials would travel in clear text", raw)
		}
	default:
		return "", fmt.Errorf("%q is no server URL: https://vibemon.example.com", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

// serverClient follows no redirect: a 3xx is an answer, never a second place the request goes.
var serverClient = &http.Client{
	Timeout:       2 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

// sendHandover posts the bundle and answers which keys the server holds: those its receipt names, a
// receipt that names the transfer and every key sent. Without a receipt (a transport failure, a 5xx)
// it asks the server which of the keys it holds; a refusal (4xx) or an answer that is no receipt
// holds nothing.
func sendHandover(base, key string, bundle *handoverBundle) (map[string]bool, error) {
	raw, err := json.Marshal(bundle)
	if err != nil {
		return nil, err
	}
	status, answer, err := postToServer(base+HandoverPath, key, raw)
	if err == nil && status == http.StatusOK {
		held, receiptErr := heldBy(answer, bundle)
		if receiptErr != nil {
			return nil, receiptErr
		}
		return held, nil
	}
	if err == nil && status/100 != 5 {
		return nil, fmt.Errorf("the server refused the handover: %d %s", status, strings.TrimSpace(string(answer)))
	}
	cause := err
	if cause == nil {
		cause = fmt.Errorf("%d %s", status, strings.TrimSpace(string(answer)))
	}
	held, statusErr := askHeld(base, key, bundle)
	if statusErr != nil {
		return nil, fmt.Errorf("%w, and asking what it holds failed too, keep this Mac off the network until `vibemon handover` runs again: %v", cause, statusErr)
	}
	return held, cause
}

// heldBy reads a receipt: the transfer must be the bundle's and every key sent must be named.
func heldBy(answer []byte, bundle *handoverBundle) (map[string]bool, error) {
	var receipt HandoverReceipt
	if err := json.Unmarshal(answer, &receipt); err != nil || receipt.Transfer != bundle.Transfer {
		return nil, errors.New("the answer is no receipt of this handover; nothing was forgotten here")
	}
	held := map[string]bool{}
	for _, item := range receipt.Accounts {
		if item.Held {
			held[item.Key] = true
		}
	}
	for _, account := range bundle.Accounts {
		if !held[account.Entry.UUID] {
			return nil, fmt.Errorf("the receipt does not name %s as held; nothing was forgotten here", account.Entry.Email)
		}
	}
	for _, warning := range []string{receipt.OwnershipError, receipt.HistoryError, receipt.AuditError} {
		if warning != "" {
			fmt.Fprintln(os.Stderr, "vibemon: the server holds the accounts, but:", warning)
		}
	}
	return held, nil
}

// askHeld asks the server which of the bundle's keys its vault holds.
func askHeld(base, key string, bundle *handoverBundle) (map[string]bool, error) {
	var keys []string
	for _, account := range bundle.Accounts {
		keys = append(keys, account.Entry.UUID)
	}
	raw, _ := json.Marshal(map[string]any{"transfer": bundle.Transfer, "keys": keys})
	status, answer, err := postToServer(base+HandoverStatusPath, key, raw)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("%d %s", status, strings.TrimSpace(string(answer)))
	}
	var holding HandoverStatus
	if err := json.Unmarshal(answer, &holding); err != nil {
		return nil, err
	}
	held := map[string]bool{}
	for _, k := range holding.Held {
		if slices.Contains(keys, k) {
			held[k] = true
		}
	}
	return held, nil
}

func postToServer(target, key string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, target, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	response, err := serverClient.Do(request)
	if err != nil {
		return 0, nil, err
	}
	defer response.Body.Close()
	answer, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	return response.StatusCode, answer, err
}

func confirmed(prompt string) bool {
	fmt.Print(prompt)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y") || strings.EqualFold(strings.TrimSpace(line), "yes")
}

// handoverList is the accounts a handover would send, read without any lock, for the question.
func handoverList(emails []string) ([]*Account, error) {
	v, err := loadVault()
	if err != nil {
		return nil, err
	}
	own, err := claudeCodesOwn(v)
	if err != nil {
		return nil, err
	}
	var listed []*Account
	for _, a := range v.sorted() {
		if len(emails) > 0 && !slices.ContainsFunc(emails, func(e string) bool { return strings.EqualFold(e, a.Email) }) {
			continue
		}
		if own[a.UUID] || a.kind() == kindCodex && a.APIKey == "" && isOwnCodexHome(codexHome(a.Email)) {
			continue
		}
		listed = append(listed, a)
	}
	if len(listed) == 0 {
		return nil, errors.New("no account to hand over")
	}
	return listed, nil
}

func accountKeys(accounts []*Account) []string {
	keys := make([]string, 0, len(accounts))
	for _, a := range accounts {
		keys = append(keys, a.UUID)
	}
	return keys
}

func bundleKeysOf(bundle *handoverBundle) []string {
	keys := make([]string, 0, len(bundle.Accounts))
	for _, account := range bundle.Accounts {
		keys = append(keys, account.Entry.UUID)
	}
	return keys
}
