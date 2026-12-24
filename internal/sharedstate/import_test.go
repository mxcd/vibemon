package sharedstate_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/mxcd/vibemon/internal/core"
	"github.com/mxcd/vibemon/internal/sharedstate"
)

// installation is a state directory and a directory of codex homes, all of it made up.
type installation struct {
	t            *testing.T
	state, homes string
}

const (
	claudeVault = `"u-1":{"uuid":"u-1","email":"one@example.com","oauth":{"accessToken":"made-up access one","refreshToken":"made-up refresh one","expiresAt":1}},
"u-2":{"uuid":"u-2","email":"two@example.com","oauth":{"accessToken":"","refreshToken":""},"headlessToken":"made-up setup token"},
"codex:three@example.com":{"uuid":"codex:three@example.com","email":"three@example.com","kind":"codex","oauth":{"accessToken":"","refreshToken":""}}`
	keyVault = `"key:a":{"uuid":"key:a","email":"a","apiKey":"made-up key","oauth":{"accessToken":"","refreshToken":""}}`

	codexLogin = `{"tokens":{"access_token":"made-up access three","refresh_token":"made-up refresh three","account_id":"id"},"other":true}`
	runsBody   = `{"runs":{"r-1":{"expires":1,"account":"u-1"},"r-2":{"expires":2}},"spend":{"key:a":{"month":"2026-12","microUsd":7}},"batches":[{"id":"batch-1"}]}`
)

func newInstallation(t *testing.T, vault string) *installation {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	root := t.TempDir()
	in := &installation{t: t, state: filepath.Join(root, "state"), homes: filepath.Join(root, "codex")}
	in.write(in.state, "vault.json", "{"+vault+"}")
	in.write(in.state, "runs.json", runsBody)
	in.write(in.state, "prefs.json", `{"autoSwitch":true}`)
	in.write(in.state, "fleet.json", `{"bench":{"key:a":{"until":"2026-12-01T00:00:00Z","reason":"usage limit"}}}`)
	if strings.Contains(vault, "codex:three") {
		in.write(filepath.Join(in.homes, "three@example.com"), "auth.json", codexLogin)
		in.write(filepath.Join(in.homes, ".login-1"), "auth.json", `{"tokens":{"access_token":"nobody's"}}`)
	}
	// the locks a server leaves behind
	for _, lock := range in.locks() {
		in.write(filepath.Dir(lock), filepath.Base(lock), "4711")
	}
	return in
}

func (in *installation) write(dir, name, body string) {
	in.t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		in.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
		in.t.Fatal(err)
	}
}

// locks are the lock files of the installation.
func (in *installation) locks() []string {
	locks := []string{}
	for _, name := range []string{"serve.lock", "vault.lock", "prefs.lock", "fleet.json.lock"} {
		locks = append(locks, filepath.Join(in.state, name))
	}
	homes, _ := filepath.Glob(filepath.Join(in.homes, "*"))
	for _, home := range homes {
		locks = append(locks, filepath.Join(home, ".vibemon-refresh.lock"))
	}
	return locks
}

// files is every file of both directories, with what it holds.
func (in *installation) files() map[string]string {
	in.t.Helper()
	found := map[string]string{}
	for _, root := range []string{in.state, in.homes} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			if err != nil || entry.IsDir() {
				return err
			}
			body, err := os.ReadFile(path)
			found[strings.TrimPrefix(path, filepath.Dir(in.state))] = string(body)
			return err
		})
		if err != nil {
			in.t.Fatal(err)
		}
	}
	return found
}

// run imports once, as the command does.
func (in *installation) run(store *sharedstate.Store, check bool) error {
	source, err := core.OpenImportSource(in.state, in.homes)
	if err != nil {
		return err
	}
	defer source.Close()
	return store.Import(context.Background(), source, check)
}

func (w *world) importer() *sharedstate.Store {
	store := w.open("import")
	store.StopSettling()
	return store
}

// stored is what the database holds, opened, but the filing ids, which an import gives anew.
func (w *world) stored() map[string]string {
	w.t.Helper()
	// only the active one reads the runs
	w.expire()
	store := w.active("reader")
	found := map[string]string{}
	for _, name := range []string{"vault", "fleet", "preferences", "meter"} {
		body, err := store.Read(name)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			w.t.Fatal(err)
		}
		if name == "vault" {
			var v map[string]map[string]any
			if err := json.Unmarshal(body, &v); err != nil {
				w.t.Fatal(err)
			}
			for _, account := range v {
				delete(account, "id")
			}
			body, _ = json.Marshal(v)
		}
		found["document "+name] = string(body)
	}
	for _, key := range []string{"u-1", "u-2", "key:a", "codex:three@example.com"} {
		login, err := store.Login(key)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			w.t.Fatal(err)
		}
		found["login "+key] = string(login.Body)
	}
	defer w.expire()
	runs, _, _, err := store.Runs()
	if err != nil {
		w.t.Fatal(err)
	}
	for id, body := range runs {
		found["run "+id] = string(body)
	}
	return found
}

var errBroken = errors.New("broken off")

// breaks are the places an import can stop at: each of its two commits, lost before or after the
// database took it, and each change it makes outside them.
func breaks(t *testing.T, vault string) map[string]func(*sharedstate.Store) {
	t.Helper()
	w, in := newWorld(t), newInstallation(t, vault)
	store := w.importer()
	var steps []string
	store.SetImportStep(func(step string) error { steps = append(steps, step); return nil })
	if err := in.run(store, false); err != nil {
		t.Fatal(err)
	}
	found := map[string]func(*sharedstate.Store){}
	for i, step := range steps {
		found[fmt.Sprintf("after step %d, %s", i, filepath.Base(step))] = func(s *sharedstate.Store) {
			at := 0
			s.SetImportStep(func(string) error {
				if at++; at > i {
					return errBroken
				}
				return nil
			})
		}
	}
	for commit, name := range []string{"the replacing", "the completing"} {
		for _, taken := range []bool{false, true} {
			found[fmt.Sprintf("at %s commit, taken %v", name, taken)] = func(s *sharedstate.Store) {
				at := 0
				s.SetCommit(func(ctx context.Context, tx pgx.Tx) error {
					if at++; at != commit+1 {
						return tx.Commit(ctx)
					}
					if taken {
						if err := tx.Commit(ctx); err != nil {
							return err
						}
					}
					return errBroken
				})
			}
		}
	}
	return found
}

func TestImportBreaksOffAnywhere(t *testing.T) {
	ctx := context.Background()
	for kind, vault := range map[string]string{"with logins": claudeVault + "," + keyVault, "with API keys only": keyVault} {
		t.Run(kind, func(t *testing.T) {
			w, in := newWorld(t), newInstallation(t, vault)
			if err := in.run(w.importer(), false); err != nil {
				t.Fatal(err)
			}
			want, wantFiles := w.stored(), in.files()
			for name, breakOff := range breaks(t, vault) {
				t.Run(name, func(t *testing.T) {
					w, in := newWorld(t), newInstallation(t, vault)
					store := w.importer()
					breakOff(store)
					if err := in.run(store, false); !errors.Is(err, errBroken) {
						t.Fatalf("the first run: %v", err)
					}
					row, err := store.Leadership(ctx)
					if err != nil {
						t.Fatal(err)
					}
					_, done, err := store.ImportedAt(ctx)
					if err != nil {
						t.Fatal(err)
					}
					// Once something was written, nobody becomes active until the files are retired.
					if row.Phase == "importing" {
						if became, err := w.open("early").BecomeActive(ctx, "early:6664", "s"); err != nil || became {
							t.Fatalf("active during the import: %v, %v", became, err)
						}
					}
					if done {
						for path := range in.files() {
							if strings.HasSuffix(path, "vault.json") || strings.HasSuffix(path, "auth.json") || strings.HasSuffix(path, "runs.json") {
								t.Fatalf("complete with %s left", path)
							}
						}
					}
					err = in.run(w.importer(), false)
					if done != errors.Is(err, sharedstate.ErrImported) || !done && err != nil {
						t.Fatalf("the second run, completed before %v: %v", done, err)
					}
					if got := w.stored(); !maps.Equal(got, want) {
						t.Fatalf("stored\n%v\nwant\n%v", got, want)
					}
					if got := in.files(); !maps.Equal(got, wantFiles) {
						t.Fatalf("files %v, want %v", slices.Sorted(maps.Keys(got)), slices.Sorted(maps.Keys(wantFiles)))
					}
					if _, done, err := store.ImportedAt(ctx); err != nil || !done {
						t.Fatal("not completed", err)
					}
				})
			}
		})
	}
}

func TestImport(t *testing.T) {
	ctx, w := context.Background(), newWorld(t)
	in := newInstallation(t, claudeVault+","+keyVault)
	if err := in.run(w.importer(), false); err != nil {
		t.Fatal(err)
	}
	got := w.stored()
	for name, part := range map[string]string{
		"login u-1":                     "made-up refresh one",
		"login codex:three@example.com": codexLogin,
		"document vault":                "made-up setup token",
		"document preferences":          "autoSwitch",
		"document meter":                "batch-1",
		"run r-2":                       `"expires":2`,
	} {
		if !strings.Contains(got[name], part) {
			t.Errorf("%s: %q holds no %q", name, got[name], part)
		}
	}
	if _, ok := got["login u-2"]; ok || strings.Contains(got["document vault"], "made-up refresh") {
		t.Errorf("the logins: %v", got)
	}
	if n := w.count(`SELECT count(*) FROM logins WHERE not_before > clock_timestamp() + interval '50 seconds'`); n != 2 {
		t.Errorf("%d logins wait", n)
	}
	for path := range in.files() {
		if strings.HasSuffix(path, "vault.json") || strings.HasSuffix(path, "auth.json") || strings.HasSuffix(path, "runs.json") {
			t.Errorf("%s is not retired", path)
		}
	}

	// A completed import is never repeated over what a replica wrote since.
	active := w.active("replica")
	if err := active.FileLogin("u-1", []byte("newer"), "made-up newer refresh"); err != nil {
		t.Fatal(err)
	}
	active.StepDown()
	w.expire()
	in.write(in.state, "vault.json", "{"+claudeVault+"}")
	if err := os.Remove(filepath.Join(in.state, "vault.json.imported")); err != nil {
		t.Fatal(err)
	}
	if err := in.run(w.importer(), false); !errors.Is(err, sharedstate.ErrImported) {
		t.Fatalf("again: %v", err)
	}
	if login, err := w.open("after").Login("u-1"); err != nil || string(login.Body) != "newer" {
		t.Fatalf("the newer login: %q, %v", login.Body, err)
	}
	if _, done, err := active.ImportedAt(ctx); err != nil || !done {
		t.Fatal(done, err)
	}
}

// An old server started by mistake before every file is retired has written the newer login.
func TestImportReadsTheNewerFileAgain(t *testing.T) {
	w, in := newWorld(t), newInstallation(t, claudeVault)
	store := w.importer()
	store.SetImportStep(func(string) error { return errBroken })
	if err := in.run(store, false); !errors.Is(err, errBroken) {
		t.Fatal(err)
	}
	in.write(filepath.Join(in.homes, "three@example.com"), "auth.json", `{"tokens":{"access_token":"a","refresh_token":"made-up newer"}}`)
	in.write(in.state, "runs.json", `{"runs":{"r-3":{"expires":3}}}`)
	if err := in.run(w.importer(), false); err != nil {
		t.Fatal(err)
	}
	got := w.stored()
	if !strings.Contains(got["login codex:three@example.com"], "made-up newer") || got["run r-1"] != "" || got["run r-3"] == "" {
		t.Fatal(got)
	}
}

func TestImportStopsAtANewCredential(t *testing.T) {
	ctx, w := context.Background(), newWorld(t)
	in := newInstallation(t, claudeVault)
	store := w.importer()
	store.SetImportStep(func(step string) error {
		if strings.HasSuffix(step, "vault.json") {
			in.write(in.state, "capture-pending-1.json", "{}")
		}
		return nil
	})
	if err := in.run(store, false); err == nil || !strings.Contains(err.Error(), "capture-pending-1.json") {
		t.Fatal(err)
	}
	if _, done, err := store.ImportedAt(ctx); err != nil || done {
		t.Fatal(done, err)
	}
}

// A home or a credential file that comes in after the installation was read stays as it is: before
// anything is renamed, and at the end before the import completes.
func TestImportRetiresOnlyWhatItRead(t *testing.T) {
	for name, step := range map[string]string{"before the first file is retired": "replaced", "while files are retired": "vault.json"} {
		t.Run(name, func(t *testing.T) {
			ctx, w := context.Background(), newWorld(t)
			in := newInstallation(t, claudeVault)
			store := w.importer()
			late := filepath.Join(in.homes, "late@example.com")
			vault := filepath.Join(in.state, "vault.json")
			store.SetImportStep(func(at string) error {
				if strings.HasSuffix(at, step) {
					in.write(late, "auth.json", codexLogin)
				}
				return nil
			})
			err := in.run(store, false)
			if err == nil || !strings.Contains(err.Error(), late) || !strings.Contains(err.Error(), "import again") {
				t.Fatalf("the import: %v", err)
			}
			if body, err := os.ReadFile(filepath.Join(late, "auth.json")); err != nil || string(body) != codexLogin {
				t.Fatalf("the login that came in: %q, %v", body, err)
			}
			if _, err := os.Lstat(vault); step == "replaced" && err != nil {
				t.Fatalf("a file was renamed: %v", err)
			}
			if _, done, err := store.ImportedAt(ctx); err != nil || done {
				t.Fatal("completed", done, err)
			}
			if err := in.run(w.importer(), false); err != nil {
				t.Fatalf("again: %v", err)
			}
			if _, err := os.Lstat(filepath.Join(late, "auth.json.imported")); err != nil {
				t.Fatalf("the login that came in was not retired by the second run: %v", err)
			}
		})
	}
}

// A file that is valid JSON with a value of the wrong type would be imported and retired, and then no
// replica could ever start: it is refused before anything is written.
func TestImportRefusesWhatNoReplicaStartsWith(t *testing.T) {
	for name, c := range map[string]struct{ file, body, want string }{
		"preferences, projects": {"prefs.json", `{"projects":{}}`, "prefs.json"},
		"preferences, switch":   {"prefs.json", `{"autoSwitch":"false"}`, "prefs.json"},
		"a run":                 {"runs.json", `{"runs":{"r-made-up":{"expires":"yesterday"}}}`, "the run r-made-up"},
		"the spend":             {"runs.json", `{"spend":{"key:a":{"month":7}}}`, "runs.json"},
		"the batches":           {"runs.json", `{"batches":{}}`, "runs.json"},
		"the fleet ledger":      {"fleet.json", `{"bench":[]}`, "fleet.json"},
	} {
		t.Run(name, func(t *testing.T) {
			w, in := newWorld(t), newInstallation(t, claudeVault)
			in.write(in.state, c.file, c.body)
			before := in.files()
			for _, check := range []bool{true, false} {
				err := in.run(w.importer(), check)
				if err == nil || !strings.Contains(err.Error(), filepath.Join(in.state, c.file)) || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("check %v: %v", check, err)
				}
				if strings.Contains(err.Error(), "yesterday") {
					t.Errorf("the refusal quotes the file: %v", err)
				}
			}
			if !maps.Equal(in.files(), before) {
				t.Error("files changed")
			}
			if n := w.count(`SELECT (SELECT count(*) FROM logins) + (SELECT count(*) FROM documents) + (SELECT count(*) FROM runs) +
				(SELECT count(*) FROM leadership WHERE phase <> 'new')`); n != 0 {
				t.Errorf("the database was written: %d", n)
			}
		})
	}
}

// A program that does not know vibemon's locks exchanges a login after it was read.
func TestImportCompletesOnlyWithWhatItRetired(t *testing.T) {
	const newer = `{"tokens":{"access_token":"made-up access new","refresh_token":"made-up refresh new","account_id":"id"}}`
	for name, retiredBefore := range map[string]bool{"a login": false, "a login retired by a run before": true} {
		t.Run(name, func(t *testing.T) {
			ctx, w := context.Background(), newWorld(t)
			in := newInstallation(t, claudeVault)
			login := filepath.Join(in.homes, "three@example.com", "auth.json")
			if retiredBefore {
				broken := w.importer()
				broken.SetImportStep(func(step string) error {
					if step == "all retired" {
						return errBroken
					}
					return nil
				})
				if err := in.run(broken, false); !errors.Is(err, errBroken) {
					t.Fatal(err)
				}
				login += ".imported"
			}
			store := w.importer()
			store.SetImportStep(func(step string) error {
				if step == "replaced" {
					in.write(filepath.Dir(login), filepath.Base(login), newer)
				}
				return nil
			})
			err := in.run(store, false)
			if err == nil || !strings.Contains(err.Error(), "auth.json.imported changed") || !strings.Contains(err.Error(), "import again") {
				t.Fatalf("the import: %v", err)
			}
			if strings.Contains(err.Error(), "made-up") {
				t.Errorf("the refusal quotes the file: %v", err)
			}
			if _, done, err := store.ImportedAt(ctx); err != nil || done {
				t.Fatal("completed", done, err)
			}
			if err := in.run(w.importer(), false); err != nil {
				t.Fatalf("again: %v", err)
			}
			if got := w.stored()["login codex:three@example.com"]; got != newer {
				t.Errorf("imported: %s", got)
			}
		})
	}
}

// A lock that is a link would truncate what it leads to.
func TestImportTakesNoLockThroughALink(t *testing.T) {
	for _, check := range []bool{true, false} {
		for _, lock := range []string{"state/serve.lock", "state/vault.lock", "state/prefs.lock", "state/fleet.json.lock", "codex/three@example.com/.vibemon-refresh.lock"} {
			t.Run(fmt.Sprintf("%s check %v", lock, check), func(t *testing.T) {
				w, in := newWorld(t), newInstallation(t, claudeVault)
				login := filepath.Join(in.homes, "three@example.com", "auth.json")
				path := filepath.Join(filepath.Dir(in.state), filepath.FromSlash(lock))
				if err := errors.Join(os.Remove(path), os.Symlink(login, path)); err != nil {
					t.Fatal(err)
				}
				err := in.run(w.importer(), check)
				if err == nil || !strings.Contains(err.Error(), "is a link") {
					t.Errorf("the import: %v", err)
				}
				if body, err := os.ReadFile(login); err != nil || string(body) != codexLogin {
					t.Errorf("the login behind the link: %q, %v", body, err)
				}
			})
		}
	}
}

func TestImportCheck(t *testing.T) {
	w, in := newWorld(t), newInstallation(t, claudeVault)
	before := in.files()
	if err := in.run(w.importer(), true); err != nil {
		t.Fatal(err)
	}
	if !maps.Equal(in.files(), before) {
		t.Fatal("a dry run changed files")
	}
	if n := w.count(`SELECT (SELECT count(*) FROM logins) + (SELECT count(*) FROM documents) + (SELECT count(*) FROM runs) +
		(SELECT count(*) FROM leadership WHERE phase <> 'new')`); n != 0 {
		t.Fatalf("a dry run wrote: %d", n)
	}
}

func TestImportRefuses(t *testing.T) {
	twice := claudeVault + `,"u-4":{"uuid":"u-4","email":"four@example.com","oauth":{"accessToken":"x","refreshToken":"made-up refresh one"}}`
	for _, c := range []struct {
		name, vault, want string
		arrange           func(t *testing.T, w *world, in *installation)
	}{
		{name: "a vibemon.db", want: "vibemon.db", arrange: func(_ *testing.T, _ *world, in *installation) { in.write(in.state, "vibemon.db", "") }},
		{name: "a pending capture", want: "capture --pending", arrange: func(_ *testing.T, _ *world, in *installation) {
			in.write(in.state, "capture-pending-9.json", "{}")
		}},
		{name: "both names", want: "both", arrange: func(_ *testing.T, _ *world, in *installation) { in.write(in.state, "vault.json.imported", "{}") }},
		{name: "one refresh token twice", vault: twice, want: "same refresh token"},
		{name: "no vault", want: "holds no installation", arrange: func(t *testing.T, _ *world, in *installation) {
			if err := os.Remove(filepath.Join(in.state, "vault.json")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "a wrong directory of homes", want: "codex homes", arrange: func(_ *testing.T, _ *world, in *installation) { in.homes += "-elsewhere" }},
		{name: "a home that is a link", want: "is a link", arrange: func(t *testing.T, _ *world, in *installation) {
			if err := os.Symlink(t.TempDir(), filepath.Join(in.homes, "linked@example.com")); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "an auth.json that is a link", want: "is a link", arrange: func(t *testing.T, _ *world, in *installation) {
			path := filepath.Join(in.homes, "three@example.com", "auth.json")
			if err := errors.Join(os.Rename(path, path+".real"), os.Symlink(path+".real", path)); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "the interactive home", want: "interactive", arrange: func(_ *testing.T, _ *world, in *installation) {
			in.homes = filepath.Join(os.Getenv("HOME"), ".codex")
			in.write(in.homes, "auth.json", codexLogin)
		}},
		{name: "the desktop app's homes", want: "desktop app", arrange: func(t *testing.T, _ *world, in *installation) {
			if runtime.GOOS != "darwin" {
				t.Skip("the desktop app keeps its logins in files elsewhere only on a Mac")
			}
			in.homes = filepath.Join(os.Getenv("HOME"), ".vibemon", "codex")
			in.write(filepath.Join(in.homes, "three@example.com"), "auth.json", codexLogin)
		}},
		{name: "a running server", want: "still runs", arrange: func(t *testing.T, _ *world, in *installation) {
			f, err := os.OpenFile(filepath.Join(in.state, "serve.lock"), os.O_CREATE|os.O_RDWR, 0o600)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { f.Close() })
			if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
				t.Fatal(err)
			}
		}},
		{name: "an active replica", want: "replica is active", arrange: func(_ *testing.T, w *world, _ *installation) { w.active("replica") }},
		{name: "a database with accounts", want: "holds accounts", arrange: func(t *testing.T, w *world, _ *installation) {
			active := w.active("replica")
			if err := active.Write("vault", []byte(`{"key:a":{}}`)); err != nil {
				t.Fatal(err)
			}
			w.expire()
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			vault := c.vault
			if vault == "" {
				vault = claudeVault
			}
			w, in := newWorld(t), newInstallation(t, vault)
			if c.arrange != nil {
				c.arrange(t, w, in)
			}
			logins := w.count(`SELECT count(*) FROM logins`)
			for _, check := range []bool{true, false} {
				if err := in.run(w.importer(), check); err == nil || !strings.Contains(err.Error(), c.want) {
					t.Fatalf("check %v: %v", check, err)
				}
			}
			if w.count(`SELECT count(*) FROM logins`) != logins || w.count(`SELECT count(*) FROM leadership WHERE phase = 'importing'`) != 0 {
				t.Fatal("something was written")
			}
		})
	}
}

// A database that a replica used without any account takes an import.
func TestImportIntoAnEmptyUsedDatabase(t *testing.T) {
	w, in := newWorld(t), newInstallation(t, claudeVault)
	active := w.active("replica")
	if err := active.Write("vault", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	w.expire()
	if err := in.run(w.importer(), false); err != nil {
		t.Fatal(err)
	}
}

func TestImportCleansReasons(t *testing.T) {
	w, in := newWorld(t), newInstallation(t, claudeVault)
	reasons := map[string]string{
		"a": "session limit", "b": "model cap: opus", "c": "login rejected: vibemon codex add three@example.com",
		"d": "key rejected: replace with vibemon add-key", "e": "seven_day_opus limit",
		"f": "Your usage limit is reached, token made-up-secret", "g": "model cap: made-up-secret", "h": "HTTP 500 made-up-secret",
	}
	bench := map[string]any{}
	for key, reason := range reasons {
		bench[key] = map[string]any{"until": "2026-12-01T00:00:00Z", "reason": reason}
	}
	ledger, _ := json.Marshal(map[string]any{"bench": bench})
	in.write(in.state, "fleet.json", string(ledger))
	if err := in.run(w.importer(), false); err != nil {
		t.Fatal(err)
	}
	var stored struct {
		Bench map[string]struct {
			Until  time.Time
			Reason string
		}
	}
	if err := json.Unmarshal([]byte(w.stored()["document fleet"]), &stored); err != nil {
		t.Fatal(err)
	}
	want := maps.Clone(reasons)
	want["f"], want["g"], want["h"] = "usage limit", "failed", "failed"
	for key, reason := range want {
		if got := stored.Bench[key]; got.Reason != reason || got.Until.IsZero() {
			t.Errorf("%s: %q until %v, want %q", key, got.Reason, got.Until, reason)
		}
	}
}

func TestImportTakesLoginsWithoutARefreshToken(t *testing.T) {
	w := newWorld(t)
	in := newInstallation(t, `"u-1":{"uuid":"u-1","email":"one@example.com","oauth":{"accessToken":"a","refreshToken":""}},
"u-4":{"uuid":"u-4","email":"four@example.com","oauth":{"accessToken":"b","refreshToken":""}}`)
	if err := in.run(w.importer(), false); err != nil {
		t.Fatal(err)
	}
	if n := w.count(`SELECT count(*) FROM logins WHERE digest IS NULL`); n != 2 {
		t.Fatalf("%d logins without a digest", n)
	}
}
