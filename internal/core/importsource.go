package core

// The files of an installation as vibemon state import reads them and retires them. Everything is
// found under the two directories given: nothing here asks the environment where the state lies, and
// nothing reads a secret through secrets, which is the keychain on a Mac.

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/user"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"

	"github.com/mxcd/vibemon/internal/state"
)

// imported is the suffix of a credential file the import has read and taken out of use.
const imported = ".imported"

// ImportSource is an installation whose locks are held, so that nothing else changes its files.
type ImportSource struct {
	state, homes string
	locks        []func()
	// locked are the homes whose refresh lock is held. read are the credential and run files Read
	// read, by the name they had, with the digest of what was in them. Nothing else is retired.
	locked map[string]bool
	read   map[string][sha256.Size]byte
	// Notes is what Read passed over, for the person who runs the import.
	Notes []string
}

// OpenImportSource takes every lock of the installation in the order the code takes them and keeps
// them until Close. A running vibemon serve is refused, and so is a directory the import may not
// touch.
func OpenImportSource(stateDir, homesDir string) (*ImportSource, error) {
	if stateDir == "" || homesDir == "" {
		return nil, errors.New("the state directory and the directory of the codex homes have to be named")
	}
	s := &ImportSource{state: filepath.Clean(stateDir), homes: filepath.Clean(homesDir),
		locked: map[string]bool{}, read: map[string][sha256.Size]byte{}}
	if info, err := os.Stat(s.state); err != nil || !info.IsDir() {
		return nil, fmt.Errorf("%s is no state directory", s.state)
	}
	if err := s.refuseDirectories(); err != nil {
		return nil, err
	}
	if err := s.lock(); err != nil {
		s.Close()
		return nil, err
	}
	return s, nil
}

// refuseDirectories refuses the directories the import may not touch.
func (s *ImportSource) refuseDirectories() error {
	return errors.Join(refuseDirectory(s.state), refuseDirectory(s.homes))
}

// refuseDirectory refuses dir when it is, or lies in, the user's interactive Codex home or, on a Mac,
// a directory of the desktop app, whose logins the import would rename out from under it.
func refuseDirectory(dir string) error {
	for _, home := range userHomes() {
		if within(dir, filepath.Join(home, ".codex")) {
			return fmt.Errorf("%s is the interactive login (~/.codex) and is never imported", dir)
		}
		if runtime.GOOS != "darwin" {
			continue
		}
		for _, own := range []string{filepath.Join(home, "Library", "Application Support", "vibemon"), filepath.Join(home, ".vibemon")} {
			if within(dir, own) {
				return fmt.Errorf("%s belongs to the desktop app and is never imported", dir)
			}
		}
	}
	return nil
}

// systemHome is the home the system knows for this user; tests replace it.
var systemHome = func() (string, error) {
	u, err := user.Current()
	if err != nil {
		return "", err
	}
	return u.HomeDir, nil
}

// userHomes are the homes whose directories are the user's: HOME, and whatever HOME says, the one the
// system knows.
func userHomes() []string {
	homes := []string{os.Getenv("HOME")}
	if home, err := systemHome(); err == nil {
		homes = append(homes, home)
	}
	// without a home a directory of it would be a relative path, one of wherever this runs
	return slices.DeleteFunc(homes, func(home string) bool { return home == "" })
}

// within reports whether dir is of, or lies in it: it or one of its parents is that directory, by
// the path as written or by the path behind its links.
func within(dir, of string) bool {
	paths := []string{dir}
	if resolved, err := filepath.EvalSymlinks(dir); err == nil {
		paths = append(paths, resolved)
	}
	for _, path := range paths {
		path, err := filepath.Abs(path)
		if err != nil {
			return true // where it lies is unknown: refused
		}
		for {
			if sameDir(path, of) {
				return true
			}
			parent := filepath.Dir(path)
			if parent == path {
				break
			}
			path = parent
		}
	}
	return false
}

// sameDir: by name, as the file system of a Mac compares it there, and by file for links.
func sameDir(a, b string) bool {
	absolute := func(path string) string {
		if full, err := filepath.Abs(path); err == nil {
			return full
		}
		return path
	}
	if first, second := absolute(a), absolute(b); first == second || runtime.GOOS == "darwin" && strings.EqualFold(first, second) {
		return true
	}
	first, errFirst := os.Stat(a)
	second, errSecond := os.Stat(b)
	return errFirst == nil && errSecond == nil && os.SameFile(first, second)
}

func (s *ImportSource) lock() error {
	release, err := importLock(filepath.Join(s.state, "serve.lock"), false)
	if err != nil {
		return err
	}
	s.locks = append(s.locks, release)
	for _, name := range []string{"vault.lock", "prefs.lock", "fleet.json.lock"} {
		release, err := importLock(filepath.Join(s.state, name), true)
		if err != nil {
			return err
		}
		s.locks = append(s.locks, release)
	}
	homes, err := s.codexHomes()
	if err != nil {
		return err
	}
	for _, home := range homes {
		if err := refuseDirectory(home); err != nil {
			return err
		}
		release, err := importLock(filepath.Join(home, codexRefreshLock), true)
		if err != nil {
			return err
		}
		s.locks = append(s.locks, release)
		s.locked[home] = true
	}
	return nil
}

// importLock takes the flock a running server takes on path, and leaves the file as it is: a lock
// that is a link would otherwise truncate what it leads to, a login perhaps, so a link and anything
// but a regular file are refused and nothing is written into it. Without wait a held lock is an
// error: serve.lock is held for as long as a server runs.
func importLock(path string, wait bool) (release func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0o600)
	if errors.Is(err, syscall.ELOOP) {
		return nil, fmt.Errorf("the lock %s is a link: remove it", path)
	}
	if err != nil {
		return nil, err
	}
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		f.Close()
		return nil, fmt.Errorf("the lock %s is no regular file: remove it", path)
	}
	how := syscall.LOCK_EX
	if !wait {
		how |= syscall.LOCK_NB
	}
	if err := syscall.Flock(int(f.Fd()), how); err != nil {
		f.Close()
		if errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, fmt.Errorf("a vibemon serve still runs (%s is held): stop it first", path)
		}
		return nil, err
	}
	return func() { f.Close() }, nil
}

// Close gives the locks up.
func (s *ImportSource) Close() {
	for _, release := range slices.Backward(s.locks) {
		release()
	}
	s.locks = nil
}

// codexHomes are the directories in the directory of the homes, which may be missing. A link is
// refused: what it leads to is not this installation's.
func (s *ImportSource) codexHomes() ([]string, error) {
	entries, err := os.ReadDir(s.homes)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var homes []string
	for _, entry := range entries {
		path := filepath.Join(s.homes, entry.Name())
		if entry.Type()&fs.ModeSymlink != 0 {
			return nil, fmt.Errorf("%s is a link: a codex home has to be a directory", path)
		}
		if entry.IsDir() {
			homes = append(homes, path)
		}
	}
	return homes, nil
}

// sourceFile reads the credential file at path, under its own name or, once retired, the retired one,
// and notes which it read. Both at once are two states of it, and which is newer is not to be guessed.
func (s *ImportSource) sourceFile(path string) (body []byte, found bool, err error) {
	var present []string
	for _, name := range []string{path, path + imported} {
		info, err := os.Lstat(name)
		switch {
		case errors.Is(err, fs.ErrNotExist):
		case err != nil:
			return nil, false, err
		case !info.Mode().IsRegular():
			return nil, false, fmt.Errorf("%s is a link or no file", name)
		default:
			present = append(present, name)
		}
	}
	switch len(present) {
	case 0:
		return nil, false, nil
	case 2:
		return nil, false, fmt.Errorf("both %s and %s exist: keep the one with the newer login and remove the other", present[0], present[1])
	}
	body, err = os.ReadFile(present[0])
	if err != nil {
		return nil, false, err
	}
	s.read[present[0]] = sha256.Sum256(body)
	return body, true, nil
}

// Read reads the installation and refuses one that cannot be imported whole.
func (s *ImportSource) Read() (state.Snapshot, error) {
	snapshot := state.Snapshot{Documents: map[string][]byte{}, Runs: map[string][]byte{}, Logins: map[string]state.SnapshotLogin{}}
	s.Notes = nil
	clear(s.read)
	if _, err := os.Lstat(filepath.Join(s.state, "vibemon.db")); !errors.Is(err, fs.ErrNotExist) {
		return snapshot, fmt.Errorf("%s holds a vibemon.db: only an installation whose DATABASE_URL is this PostgreSQL can be imported", s.state)
	}
	pending, err := filepath.Glob(filepath.Join(s.state, "capture-pending-*.json"))
	if err != nil {
		return snapshot, err
	}
	if len(pending) > 0 {
		return snapshot, fmt.Errorf("pending logins are not filed (%s): start the old server, run `vibemon capture --pending`, stop it and import again",
			strings.Join(pending, ", "))
	}
	v, err := s.readVault()
	if err != nil {
		return snapshot, err
	}
	if err := s.readLogins(v, &snapshot); err != nil {
		return snapshot, err
	}
	if snapshot.Documents[state.DocumentVault], err = json.Marshal(v); err != nil {
		return snapshot, err
	}
	if err := s.readDocuments(v, &snapshot); err != nil {
		return snapshot, err
	}
	if err := s.readRuns(&snapshot); err != nil {
		return snapshot, err
	}
	return snapshot, s.parse(snapshot)
}

// parse refuses a snapshot no replica could start with, before anything is written or renamed: a file
// that is valid JSON may still hold a value of the wrong type, and the files are written by hand too.
func (s *ImportSource) parse(snapshot state.Snapshot) error {
	documents := maps.Clone(snapshot.Documents)
	if snapshot.Meter != nil {
		documents[documentMeter] = snapshot.Meter
	}
	logins := make(map[string][]byte, len(snapshot.Logins))
	for key, login := range snapshot.Logins {
		logins[key] = login.Body
	}
	err := parseStored(documents, logins, snapshot.Runs)
	var wrong *unparsed
	if !errors.As(err, &wrong) {
		return err
	}
	switch {
	case wrong.kind == storedRun:
		return unreadable(filepath.Join(s.state, "runs.json"), "the run "+wrong.name+": correct it, or remove it from the file", wrong.cause)
	case wrong.kind == storedLogin:
		return unreadable(filepath.Join(s.state, "vault.json"), "the login of "+wrong.name+": sign the account in again on the old server", wrong.cause)
	}
	file := map[string]string{state.DocumentVault: "vault.json", state.DocumentFleet: "fleet.json",
		state.DocumentPreferences: "prefs.json", documentMeter: "runs.json"}[wrong.name]
	advice := "correct it, or move it away to import without it"
	if wrong.name == state.DocumentVault {
		advice = "correct it"
	}
	return unreadable(filepath.Join(s.state, file), advice, wrong.cause)
}

// unreadable is the refusal of a file the engine cannot read. It names the field and never the content.
func unreadable(path, advice string, cause error) error {
	return fmt.Errorf("%s does not parse%s: %s, then import again", path, wrongField(cause), advice)
}

func (s *ImportSource) readVault() (Vault, error) {
	path := filepath.Join(s.state, "vault.json")
	raw, found, err := s.sourceFile(path)
	if err != nil {
		return nil, err
	}
	if !found {
		return nil, fmt.Errorf("%s does not exist: %s holds no installation", path, s.state)
	}
	v := Vault{}
	if err := json.Unmarshal(raw, &v); err != nil {
		return nil, unreadable(path, "correct it", err)
	}
	for key, a := range v {
		if a == nil {
			delete(v, key)
		}
	}
	v.giveFilingIDs()
	return v, nil
}

// readLogins moves every login out of the vault and the homes into the snapshot.
func (s *ImportSource) readLogins(v Vault, snapshot *state.Snapshot) error {
	holders := map[string]string{} // by refresh token
	add := func(a *Account, body []byte, refreshToken string) error {
		if other, held := holders[refreshToken]; held && refreshToken != "" {
			return fmt.Errorf("%s and %s hold the same refresh token: remove one of them on the old server", other, a.Email)
		}
		holders[refreshToken] = a.Email
		snapshot.Logins[a.UUID] = state.SnapshotLogin{Body: body, RefreshToken: refreshToken}
		return nil
	}
	logins, err := s.readHomes()
	if err != nil {
		return err
	}
	claimed := map[string]bool{}
	for _, a := range v.sorted() {
		switch {
		case a.kind() == kindClaude && a.OAuth.AccessToken != "":
			body, err := json.Marshal(a.OAuth)
			if err == nil {
				err = add(a, body, a.OAuth.RefreshToken)
			}
			if err != nil {
				return err
			}
			a.OAuth = OAuth{}
		case a.kind() == kindCodex && a.APIKey == "":
			if err := codexEmailOK(a.Email); err != nil {
				return err
			}
			if _, err := os.Stat(s.homes); err != nil {
				return fmt.Errorf("the directory of the codex homes: %w", err)
			}
			// by file, not by name: a Mac finds the home whatever the case of its letters
			own := filepath.Join(s.homes, strings.ToLower(a.Email))
			home := slices.IndexFunc(logins, func(l homeLogin) bool { return sameDir(l.home, own) })
			if home < 0 || logins[home].body == nil {
				s.Notes = append(s.Notes, a.Email+" has no login")
				continue
			}
			claimed[logins[home].home] = true
			var auth codexAuth
			if err := json.Unmarshal(logins[home].body, &auth); err != nil {
				return unreadable(codexAuthPath(logins[home].home), "sign the account in again on the old server", err)
			}
			if err := add(a, logins[home].body, auth.Tokens.RefreshToken); err != nil {
				return err
			}
		}
	}
	for _, login := range logins {
		// no account's: not imported, and retired like the others
		if login.body != nil && !claimed[login.home] {
			s.Notes = append(s.Notes, login.home+" belongs to no account: its login is not imported")
		}
	}
	return nil
}

// homeLogin is a Codex home and the login in it, nil for none.
type homeLogin struct {
	home string
	body []byte
}

// readHomes reads every home once, whether an account's or not. One that came after the locks were
// taken is not read.
func (s *ImportSource) readHomes() ([]homeLogin, error) {
	homes, err := s.codexHomes()
	if err != nil {
		return nil, err
	}
	var logins []homeLogin
	for _, home := range homes {
		if !s.locked[home] {
			return nil, cameIn(home)
		}
		body, _, err := s.sourceFile(codexAuthPath(home))
		if err != nil {
			return nil, err
		}
		logins = append(logins, homeLogin{home, body})
	}
	return logins, nil
}

// readDocuments reads the fleet ledger and the preferences, the stored reasons cleaned.
func (s *ImportSource) readDocuments(v Vault, snapshot *state.Snapshot) error {
	for name, file := range map[string]string{state.DocumentFleet: "fleet.json", state.DocumentPreferences: "prefs.json"} {
		path := filepath.Join(s.state, file)
		raw, err := os.ReadFile(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		if !json.Valid(raw) {
			return unreadable(path, "correct it, or move it away to import without it", nil)
		}
		if name == state.DocumentFleet {
			var ledger fleetState
			if err := json.Unmarshal(raw, &ledger); err != nil {
				return unreadable(path, "correct it, or move it away to import without it", err)
			}
			for key, bench := range ledger.Bench {
				bench.Reason = storedReason(bench.Reason, v)
				ledger.Bench[key] = bench
			}
			if raw, err = json.Marshal(ledger); err != nil {
				return err
			}
		}
		snapshot.Documents[name] = raw
	}
	return nil
}

// limitReasons and deadReasons are what vibemon itself writes as the reason of a bench. A release
// before them stored a provider's text.
var (
	limitReasons = []string{"usage limit", "session limit", "weekly limit", "5h limit", "seven_day_opus limit",
		"seven_day_sonnet limit", "credit balance too low", "rate limited", "usage not included in the plan",
		"no quota left", "failed"}
	deadReasons = []string{"key rejected: replace with vibemon add-key", "token rejected: replace with vibemon add-token",
		"login rejected: vibemon capture --stdin"}
)

// storedReason is reason when it is one of vibemon's own words, else what can be said without it.
func storedReason(reason string, v Vault) string {
	if slices.Contains(limitReasons, reason) || slices.Contains(deadReasons, reason) {
		return reason
	}
	if family, ok := strings.CutPrefix(reason, "model cap: "); ok && slices.Contains(modelOrder, family) {
		return reason
	}
	for _, a := range v {
		for _, own := range []string{"login rejected: vibemon codex add --auth-stdin " + a.Email, "login rejected: vibemon codex add " + a.Email} {
			if reason == own || reason == truncate(own, 90) {
				return reason
			}
		}
	}
	if strings.Contains(strings.ToLower(reason), "limit") {
		return "usage limit"
	}
	return "failed"
}

func (s *ImportSource) readRuns(snapshot *state.Snapshot) error {
	path := filepath.Join(s.state, "runs.json")
	raw, found, err := s.sourceFile(path)
	if err != nil || !found {
		return err
	}
	var doc runsDocument
	if err := json.Unmarshal(raw, &doc); err != nil {
		return unreadable(path, "correct it, or move it away to import without its runs and spend", err)
	}
	for id, body := range doc.Runs {
		snapshot.Runs[id] = body
	}
	snapshot.Meter, err = json.Marshal(meterDocument{doc.Spend, doc.Batches})
	return err
}

// Retire renames the files Read read a login or the runs from, so that no server reads one again. A
// home or a file Read did not see stops it, before anything is renamed and again at the end: it stays
// as it is and is read by the next import. step is told after each change; its error stops.
func (s *ImportSource) Retire(step func(string) error) error {
	if err := s.refuseUnread(s.read); err != nil {
		return err
	}
	for _, path := range slices.Sorted(maps.Keys(s.read)) {
		if strings.HasSuffix(path, imported) {
			continue
		}
		if _, err := os.Lstat(path); errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if _, err := os.Lstat(path + imported); !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("both %s and %s exist", path, path+imported)
		}
		if err := os.Rename(path, path+imported); err != nil {
			return err
		}
		if err := step("retired " + path); err != nil {
			return err
		}
	}
	homes, err := s.codexHomes()
	if err != nil {
		return err
	}
	for _, dir := range append(homes, s.state) {
		if err := syncDirectory(dir); err != nil {
			return err
		}
	}
	if err := s.refuseUnread(nil); err != nil { // every file that was read has its new name by now
		return err
	}
	return s.refuseChanged()
}

// refuseChanged reads every retired file once more. A program that does not know vibemon's locks may
// have written another login into it since it was read, which would be retired without being imported.
func (s *ImportSource) refuseChanged() error {
	for _, name := range slices.Sorted(maps.Keys(s.read)) {
		retired := strings.TrimSuffix(name, imported) + imported
		info, err := os.Lstat(retired)
		var body []byte
		if err == nil && info.Mode().IsRegular() {
			body, err = os.ReadFile(retired)
		}
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
		if body == nil || sha256.Sum256(body) != s.read[name] {
			return fmt.Errorf("%s changed after it was read: run the import again, which reads it as it is now", retired)
		}
	}
	return nil
}

// refuseUnread lists both directories again and refuses a pending capture, a home whose lock is not
// held, and a credential or run file that is not among read.
func (s *ImportSource) refuseUnread(read map[string][sha256.Size]byte) error {
	unread, err := filepath.Glob(filepath.Join(s.state, "capture-pending-*.json"))
	if err != nil {
		return err
	}
	homes, err := s.codexHomes()
	if err != nil {
		return err
	}
	files := []string{filepath.Join(s.state, "vault.json"), filepath.Join(s.state, "runs.json")}
	for _, home := range homes {
		if !s.locked[home] {
			unread = append(unread, home)
		}
		files = append(files, codexAuthPath(home))
	}
	for _, path := range files {
		_, known := read[path]
		if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) && !known {
			unread = append(unread, path)
		}
	}
	if len(unread) > 0 {
		return cameIn(unread...)
	}
	return nil
}

func cameIn(paths ...string) error {
	return fmt.Errorf("%s came in while the installation was imported and stays as it is: stop what still writes to this installation and import again",
		strings.Join(paths, ", "))
}

func syncDirectory(path string) error {
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	return errors.Join(dir.Sync(), dir.Close())
}
