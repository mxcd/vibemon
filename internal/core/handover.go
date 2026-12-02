package core

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/mxcd/vibemon/internal/model"
)

// The handover of accounts from a Mac to a server (plan, scope 3). A refresh token may have one
// refresher only, since Claude and ChatGPT rotate it on every refresh; so the Mac sends its accounts
// with their credentials, their usage history and their reserves to the server in one request, and
// forgets them once the server answered that it stored them. The whole of it runs under vault.lock
// and, for each pooled ChatGPT login, under its home's refresh lock: nothing on the Mac refreshes a
// handed-over login between the read and the forget. Claude Code's own login (the active account)
// and ~/.codex are never handed over (CLAUDE.md, rules 1 to 3 and the Codex rules).

// handoverVersion is the bundle's format.
const handoverVersion = 1

// HandoverPath is the server's route a handover is sent to.
const HandoverPath = "/api/v1/handover"

// handoverBundle is the wire form of a handover.
type handoverBundle struct {
	Version   int                `json:"version"`
	CreatedAt time.Time          `json:"createdAt"`
	Accounts  []handoverAccount  `json:"accounts"`
	History   []sample           `json:"history"`
	Reserves  map[string]float64 `json:"reserves,omitempty"`
}

type handoverAccount struct {
	Entry     *Account        `json:"entry"`
	CodexAuth json.RawMessage `json:"codexAuth,omitempty"`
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
	handover := &model.Handover{Version: bundle.Version, CreatedAt: bundle.CreatedAt, History: modelSamples(bundle.History),
		Reserves: bundle.Reserves}
	for _, account := range bundle.Accounts {
		if account.Entry == nil || account.Entry.UUID == "" {
			return nil, errors.New("handover: an account without its vault key")
		}
		entry, err := json.Marshal(account.Entry)
		if err != nil {
			return nil, err
		}
		handover.Accounts = append(handover.Accounts, model.HandoverAccount{Entry: entry, CodexAuth: account.CodexAuth})
	}
	return handover, nil
}

// ImportHandover files a handover's accounts into the server's vault as they came (no refresh, no
// call upstream), writes each ChatGPT login into its Codex home, and sets their reserves. An account
// the vault holds already is replaced: the Mac's tokens are the live ones. It answers the keys it
// filed; the history goes to the app's database.
func (s *Serve) ImportHandover(handover *model.Handover) ([]string, error) {
	accounts := make([]*Account, 0, len(handover.Accounts))
	for _, imported := range handover.Accounts {
		var a Account
		if err := json.Unmarshal(imported.Entry, &a); err != nil {
			return nil, fmt.Errorf("handover: %w", err)
		}
		if err := checkHandedOver(&a, imported.CodexAuth); err != nil {
			return nil, err
		}
		accounts = append(accounts, &a)
	}
	for i, a := range accounts {
		if a.kind() == kindCodex && a.APIKey == "" {
			if err := writeCodexLogin(a.Email, handover.Accounts[i].CodexAuth); err != nil {
				return nil, err
			}
		}
	}
	unlock := lockVault()
	defer unlock()
	v, err := loadVault()
	if err != nil {
		return nil, err
	}
	keys := make([]string, 0, len(accounts))
	for _, a := range accounts {
		v[a.UUID] = a
		keys = append(keys, a.UUID)
	}
	if err := saveVault(v); err != nil {
		return nil, err
	}
	if len(handover.Reserves) > 0 {
		if err := updatePrefs(func(p *prefs) error {
			for key, percent := range handover.Reserves {
				if v[key] != nil {
					if err := p.setReserve(v, key, percent); err != nil {
						return err
					}
				}
			}
			return nil
		}); err != nil {
			return nil, err
		}
	}
	for _, a := range accounts {
		if a.kind() == kindCodex {
			appendCodexOrder(a.UUID)
		}
	}
	s.changedVault()
	return keys, nil
}

// checkHandedOver refuses an entry a server must not file: one without a key or kind that matches
// it, and a ChatGPT login without its auth.json.
func checkHandedOver(a *Account, codexAuth []byte) error {
	switch {
	case a.kind() == kindCodex && a.APIKey == "":
		if a.UUID != codexKey(a.Email) || codexEmailOK(a.Email) != nil {
			return fmt.Errorf("handover: %q is no ChatGPT login's key", a.UUID)
		}
		if _, err := parseCodexAuth(".", codexAuth); err != nil {
			return fmt.Errorf("handover: the login of %s: %w", a.Email, err)
		}
	case a.APIKey != "":
		if !strings.HasPrefix(a.UUID, "key:") && !strings.HasPrefix(a.UUID, "codex:key:") {
			return fmt.Errorf("handover: %q is no API key's vault key", a.UUID)
		}
	case a.OAuth.AccessToken == "" && a.HeadlessToken == "":
		return fmt.Errorf("handover: %s carries no credential", a.Email)
	}
	return nil
}

// writeCodexLogin puts a ChatGPT login into its home on the server, under the home's refresh lock,
// atomically, as codex add --auth-stdin does for an existing home.
func writeCodexLogin(email string, raw []byte) error {
	home := codexHome(email)
	if isOwnCodexHome(home) {
		return fmt.Errorf("%s is the interactive login (~/.codex) and is never written by vibemon", home)
	}
	if err := os.MkdirAll(home, 0o700); err != nil {
		return err
	}
	release, err := lockFile(filepath.Join(home, codexRefreshLock))
	if err != nil {
		return err
	}
	defer release()
	if err := writeFileAtomic(filepath.Join(home, "auth.json"), raw, 0o600); err != nil {
		return err
	}
	linkConfig(home)
	return nil
}

const handoverUsage = "usage: vibemon handover --server <url> [--yes] [<email>...]   (the API key in VIBEMON_SERVER_KEY, scope write)"

// cmdHandover hands this Mac's accounts to a server: every account but Claude Code's login, or the
// ones named.
func cmdHandover(args []string) error {
	flags := flag.NewFlagSet("handover", flag.ContinueOnError)
	server := flags.String("server", "", "the server's URL, https://vibemon.example.com")
	yes := flags.Bool("yes", false, "hand over without asking")
	if err := flags.Parse(args); err != nil {
		return err
	}
	key := os.Getenv("VIBEMON_SERVER_KEY")
	if *server == "" || key == "" {
		return errors.New(handoverUsage)
	}
	// A running menu bar app or vibemon proxy holds the auth proxy's port and its own copy of the
	// vault, which a poll could save back over the forget.
	if listener, err := net.Listen("tcp", proxyAddr()); err != nil {
		return fmt.Errorf("quit the menu bar app and any vibemon proxy first (%s is taken): they would save the handed-over accounts back", proxyAddr())
	} else {
		listener.Close()
	}
	unlock := lockVault()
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
	fmt.Printf("hand over to %s, which becomes their only refresher:\n", *server)
	for _, account := range bundle.Accounts {
		fmt.Printf("  %-6s %s\n", account.Entry.kind(), account.Entry.Email)
	}
	fmt.Printf("  and %d usage samples of them\n", len(bundle.History))
	if !*yes && !confirmed("this Mac forgets them once the server stored them; go on? [y/N] ") {
		return errors.New("nothing handed over")
	}
	if err := sendHandover(*server, key, bundle); err != nil {
		return fmt.Errorf("the server did not take them, nothing was forgotten here: %w", err)
	}
	for _, account := range bundle.Accounts {
		a := account.Entry
		if err := forget(v, a.UUID); err != nil {
			return fmt.Errorf("the server stored them, but forgetting %s here failed, remove it with `vibemon remove %s`: %w", a.Email, a.Email, err)
		}
		if a.kind() == kindCodex && a.APIKey == "" {
			// The home stays (deleting it is a logout), but its login can no longer be refreshed here.
			home := codexHome(a.Email)
			if err := os.Rename(filepath.Join(home, "auth.json"), filepath.Join(home, "auth.json.handed-over")); err != nil {
				return fmt.Errorf("the server stored them, but %s still holds the login, delete it: %w", home, err)
			}
		}
	}
	fmt.Printf("handed over %d accounts; this Mac no longer uses or refreshes them\n", len(bundle.Accounts))
	return nil
}

// handoverOf gathers the accounts (all but Claude Code's login, or the emails named), the pooled
// ChatGPT logins' auth.json under each home's refresh lock (released by the caller), the accounts'
// usage history and reserves.
func handoverOf(v Vault, emails []string) (*handoverBundle, []func(), error) {
	active := activeUUID(v)
	bundle := &handoverBundle{Version: handoverVersion, CreatedAt: time.Now().UTC(), Reserves: map[string]float64{}}
	var releases []func()
	p := loadPrefs()
	keys := map[string]bool{}
	for _, a := range v.sorted() {
		if len(emails) > 0 && !slices.ContainsFunc(emails, func(e string) bool { return strings.EqualFold(e, a.Email) }) {
			continue
		}
		if a.kind() == kindClaude && a.UUID == active {
			fmt.Printf("  kept: %s is Claude Code's own login on this Mac\n", a.Email)
			continue
		}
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

// sendHandover posts the bundle and wants a 2xx: only then are the accounts the server's.
func sendHandover(server, key string, bundle *handoverBundle) error {
	raw, err := json.Marshal(bundle)
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, strings.TrimSuffix(server, "/")+HandoverPath, bytes.NewReader(raw))
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	request.Header.Set("Content-Type", "application/json")
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	answer, _ := io.ReadAll(io.LimitReader(response.Body, 4096))
	if response.StatusCode/100 != 2 {
		return fmt.Errorf("%s: %s", response.Status, strings.TrimSpace(string(answer)))
	}
	return nil
}

func confirmed(prompt string) bool {
	fmt.Print(prompt)
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.EqualFold(strings.TrimSpace(line), "y") || strings.EqualFold(strings.TrimSpace(line), "yes")
}

// ParseHandover reads a bundle as a server receives it (the package's ParseHandover, for the app's
// Pool).
func (s *Serve) ParseHandover(raw []byte) (*model.Handover, error) { return ParseHandover(raw) }
