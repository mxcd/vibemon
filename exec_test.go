package main

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeClaude is a shell stand-in for the CLI: each run pops one "exit|stdout|stderr" line from the
// script file and appends its token and argv to a log, so a test can assert what exec did.
const fakeClaude = `#!/bin/sh
echo "token=$CLAUDE_CODE_OAUTH_TOKEN api=${ANTHROPIC_API_KEY:-unset} home=${CODEX_HOME:-unset} okey=${OPENAI_API_KEY:-unset} args=$*" >> "$FAKE_LOG"
line=$(head -n 1 "$FAKE_SCRIPT")
tail -n +2 "$FAKE_SCRIPT" > "$FAKE_SCRIPT.tmp" && mv "$FAKE_SCRIPT.tmp" "$FAKE_SCRIPT"
code=$(printf '%s' "$line" | cut -d'|' -f1)
printf '%s' "$line" | cut -d'|' -f2
printf '%s' "$line" | cut -d'|' -f3 >&2
exit "${code:-0}"
`

type fakeRun struct {
	dir, log, script, homes string
}

func setupFake(t *testing.T, lines ...string) fakeRun {
	t.Helper()
	dir := sandbox(t)
	t.Setenv("ANTHROPIC_API_KEY", "sk-ant-api-must-not-leak")
	t.Setenv("OPENAI_API_KEY", "sk-must-not-leak")
	f := fakeRun{dir: dir, log: filepath.Join(dir, "log"), script: filepath.Join(dir, "script")}
	t.Setenv("FAKE_LOG", f.log)
	t.Setenv("FAKE_SCRIPT", f.script)
	// The same stand-in answers to both names; which one runs is the caller's argv.
	for _, name := range []string{"claude", "codex"} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(fakeClaude), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	f.homes = codexHomes(t, "x@x.io", "y@x.io")
	if err := os.WriteFile(f.script, []byte(strings.Join(lines, "\n")+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	vaultLoader = func() (Vault, error) { return testVault(), nil }
	emptyRetry = 0
	t.Cleanup(func() { vaultLoader = loadVault; emptyRetry = 30 * time.Second })
	return f
}

func (f fakeRun) attempts(t *testing.T) []string {
	t.Helper()
	raw, err := os.ReadFile(f.log)
	if err != nil {
		t.Fatal(err)
	}
	return strings.Split(strings.TrimSpace(string(raw)), "\n")
}

// runExec captures what exec prints on stdout.
func runExec(t *testing.T, args ...string) (code int, stdout string) {
	t.Helper()
	stdout = captureStdout(t, func() { code = cmdExec(args) })
	return code, stdout
}

// captureStdout returns what run prints on stdout.
func captureStdout(t *testing.T, run func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdout
	os.Stdout = w
	done := make(chan string)
	go func() {
		var b strings.Builder
		buf := make([]byte, 4096)
		for {
			n, err := r.Read(buf)
			b.Write(buf[:n])
			if err != nil {
				break
			}
		}
		done <- b.String()
	}()
	run()
	w.Close()
	os.Stdout = old
	return <-done
}

func TestExecResumesUnderNextAccountOnLimit(t *testing.T) {
	f := setupFake(t,
		`1|{"is_error":true,"result":"You've hit your session limit · resets 9:40am (Europe/Rome)"}|`,
		`0|{"result":"done"}|`,
	)
	code, out := runExec(t, "--workdir", f.dir, "--session", "11111111-1111-4111-8111-111111111111",
		"--", filepath.Join(f.dir, "claude"), "-p", "do the thing")
	if code != 0 || !strings.Contains(out, `"done"`) {
		t.Fatalf("want exit 0 with the final output, got %d %q", code, out)
	}
	at := f.attempts(t)
	if len(at) != 2 {
		t.Fatalf("want 2 attempts, got %v", at)
	}
	if !strings.Contains(at[0], "token=sk-ant-oat01-a") || !strings.Contains(at[0], "--session-id 11111111") {
		t.Errorf("first attempt must start the session under the first account: %s", at[0])
	}
	if !strings.Contains(at[1], "token=sk-ant-oat01-b") || !strings.Contains(at[1], "--resume 11111111") || !strings.Contains(at[1], "do the thing") {
		t.Errorf("second attempt must resume under the next account with the prompt: %s", at[1])
	}
	if strings.Contains(at[0], "api=sk-ant") {
		t.Error("ANTHROPIC_API_KEY leaked into the child; it would outrank the OAuth token")
	}
	st := readFleet()
	b, ok := st.benched("a")
	if !ok || !strings.Contains(b.Reason, "session limit") {
		t.Errorf("account a must be benched with the limit message, got %+v", b)
	}
	if st.turnsLastHour("a") != 1 || st.turnsLastHour("b") != 1 {
		t.Errorf("one turn per account expected, got %+v", st.Turns)
	}
}

func TestExecFallsBackAModelOnCap(t *testing.T) {
	f := setupFake(t,
		`1|{"is_error":true,"result":"You've reached your Fable limit · resets 3pm"}|`,
		`0|ok|`,
	)
	code, _ := runExec(t, "--workdir", f.dir, "--model", "fable", "--", filepath.Join(f.dir, "claude"), "-p", "x")
	if code != 0 {
		t.Fatalf("want exit 0, got %d", code)
	}
	at := f.attempts(t)
	if len(at) != 2 || !strings.Contains(at[1], "token=sk-ant-oat01-a") || !strings.Contains(at[1], "--model opus") || !strings.Contains(at[1], "--resume") {
		t.Fatalf("second attempt must stay on the account, resume, and drop to opus: %v", at)
	}
	if strings.Contains(at[1], "--model fable") {
		t.Error("the caller's --model must be replaced, not duplicated")
	}
}

func TestExecStartsOverWhenTheTranscriptNeverExisted(t *testing.T) {
	f := setupFake(t,
		`1|You've hit your session limit · resets 9:40am|`,
		`1||No conversation found with session ID 1111`,
		`0|fresh|`,
	)
	code, _ := runExec(t, "--workdir", f.dir, "--", filepath.Join(f.dir, "claude"), "-p", "x")
	if code != 0 {
		t.Fatalf("want exit 0, got %d", code)
	}
	at := f.attempts(t)
	if len(at) != 3 || !strings.Contains(at[1], "--resume") || !strings.Contains(at[2], "--session-id") {
		t.Fatalf("resume must give way to a fresh session: %v", at)
	}
	first := strings.SplitAfter(at[0], "--session-id ")[1]
	if strings.Contains(at[2], first) {
		t.Error("the fresh session must use a new id")
	}
}

func TestExecRetriesEmptyOutputAndPropagatesExitCodes(t *testing.T) {
	f := setupFake(t, `0||`, `0|there|`)
	if code, out := runExec(t, "--workdir", f.dir, "--", filepath.Join(f.dir, "claude"), "-p", "x"); code != 0 || strings.TrimSpace(out) != "there" {
		t.Fatalf("empty then ok: want 0 %q, got %d %q", "there", code, out)
	}
	if at := f.attempts(t); len(at) != 2 || !strings.Contains(at[1], "token=sk-ant-oat01-a") {
		t.Fatalf("empty output must retry the same account: %v", at)
	}

	f = setupFake(t, `1|{"is_error":true,"result":"Prompt is too long"}|`)
	if code, _ := runExec(t, "--workdir", f.dir, "--", filepath.Join(f.dir, "claude"), "-p", "x"); code != exitTooLong {
		t.Fatalf("context exhaustion must exit %d, got %d", exitTooLong, code)
	}

	// A child's exit 2 must not masquerade as "no headroom".
	f = setupFake(t, `2|nope|boom`)
	if code, _ := runExec(t, "--workdir", f.dir, "--", filepath.Join(f.dir, "claude"), "-p", "x"); code != 1 {
		t.Fatalf("a plain failure must exit 1, got %d", code)
	}
	if at := f.attempts(t); len(at) != 1 {
		t.Fatalf("a failure with stderr must not be retried as empty output: %v", at)
	}
}

func TestExecReportsWhenEveryAccountIsBenched(t *testing.T) {
	f := setupFake(t)
	_, err := updateFleet(func(st *fleetState) {
		for _, k := range []string{"a", "b", "c"} {
			st.Bench[k] = benchEntry{Until: time.Now().Add(time.Hour), Reason: "limit"}
		}
	})
	if err != nil {
		t.Fatal(err)
	}
	code, out := runExec(t, "--workdir", f.dir, "--json", "--", filepath.Join(f.dir, "claude"), "-p", "x")
	if code != exitNoHeadroom || !strings.Contains(out, "no account has headroom") {
		t.Fatalf("want exit %d with a JSON error, got %d %q", exitNoHeadroom, code, out)
	}
	if _, err := os.Stat(f.log); err == nil {
		t.Error("nothing should have run")
	}
}

// The README form: claude's own flags right after exec's, no "--" needed.
func TestParseExecArgsStopsAtClaudeFlags(t *testing.T) {
	o, err := parseExecArgs([]string{"--model", "opus", "--json", "-p", "run the tests", "--output-format", "json"})
	if err != nil {
		t.Fatal(err)
	}
	if o.Model != "opus" || !o.JSON {
		t.Errorf("wrapper flags not parsed: %+v", o)
	}
	if strings.Join(o.Command, " ") != "claude -p run the tests --output-format json" {
		t.Errorf("child args mangled: %v", o.Command)
	}
	if !hasPositionalPrompt(kindClaude, o.Command) {
		t.Error("prompt positional not detected")
	}
	if hasPositionalPrompt(kindClaude, []string{"claude", "-p", "--model", "opus", "--output-format", "json"}) {
		t.Error("flag values mistaken for a prompt")
	}
}

func TestBuildArgsOwnsSessionAndModelFlags(t *testing.T) {
	got := buildArgs([]string{"claude", "-p", "hi", "--session-id", "old", "--model=fable"}, "new", true, "opus")
	want := "claude -p hi --resume new --model opus"
	if strings.Join(got, " ") != want {
		t.Errorf("want %q, got %q", want, strings.Join(got, " "))
	}
	sid, resume := sessionFromArgs([]string{"claude", "--resume", "abc", "-p", "x"})
	if sid != "abc" || !resume {
		t.Errorf("caller's --resume must be honoured, got %q %v", sid, resume)
	}
}

// A Codex review is one turn: a limit reruns the whole command under the next account, with that
// account's CODEX_HOME and nothing of Claude's session or model surgery.
func TestExecCodexRerunsUnderNextAccountOnLimit(t *testing.T) {
	f := setupFake(t,
		`1||ERROR: You've hit your usage limit. Visit https://chatgpt.com/codex/settings/usage to purchase more credits or try again at 11:59 PM.`,
		`0|{"type":"turn.completed"}|`,
	)
	code, out := runExec(t, "--kind", "codex", "--workdir", f.dir, "--json", "--",
		filepath.Join(f.dir, "codex"), "exec", "--skip-git-repo-check", "-o", "out.md", "review this")
	if code != 0 {
		t.Fatalf("want exit 0, got %d (%s)", code, out)
	}
	if !strings.Contains(out, `"kind":"codex"`) || !strings.Contains(out, `"account":"y@x.io"`) {
		t.Errorf("the JSON must name the kind and the account that answered: %s", out)
	}
	if !strings.Contains(out, `"outcome":"limit"`) || !strings.Contains(out, `"outcome":"ok"`) {
		t.Errorf("both attempts must be reported: %s", out)
	}
	at := f.attempts(t)
	if len(at) != 2 {
		t.Fatalf("want 2 attempts, got %v", at)
	}
	for i, want := range []string{"x@x.io", "y@x.io"} {
		if !strings.Contains(at[i], "home="+filepath.Join(f.homes, want)) {
			t.Errorf("attempt %d must run in %s's home: %s", i, want, at[i])
		}
		if !strings.Contains(at[i], "okey=unset") {
			t.Errorf("OPENAI_API_KEY leaked into attempt %d; it would bill the API instead of the plan: %s", i, at[i])
		}
		if !strings.HasSuffix(at[i], "args=exec --skip-git-repo-check -o out.md review this") {
			t.Errorf("attempt %d argv was rewritten: %s", i, at[i])
		}
	}
	st := readFleet()
	b, ok := st.benched("codex:x@x.io")
	if !ok || !strings.Contains(b.Reason, "usage limit") {
		t.Errorf("the spent account must be benched with the limit message, got %+v", b)
	}
	if st.turnsLastHour("codex:x@x.io") != 1 || st.turnsLastHour("codex:y@x.io") != 1 {
		t.Errorf("one turn per account expected, got %+v", st.Turns)
	}
}

func TestExecCodexRefusesClaudeOnlyFlags(t *testing.T) {
	if _, err := parseExecArgs([]string{"--kind", "codex", "--model", "x"}); err == nil {
		t.Error("--model must be refused with --kind codex; codex takes -m itself")
	}
	if _, err := parseExecArgs([]string{"--kind", "codex", "--session", "s"}); err == nil {
		t.Error("--session must be refused with --kind codex; nothing resumes")
	}
	if _, err := parseExecArgs([]string{"--kind", "gpt"}); err == nil {
		t.Error("an unknown kind must be an error")
	}
	o, err := parseExecArgs([]string{"--kind", "codex"})
	if err != nil || strings.Join(o.Command, " ") != "codex" {
		t.Errorf("bare --kind codex must default to the codex command, got %v %v", o.Command, err)
	}
	if !isHeadless(kindCodex, []string{"codex", "exec", "-p", "prof", "hi"}) {
		t.Error("codex exec is the headless form")
	}
	if isHeadless(kindCodex, []string{"codex", "-p", "prof"}) {
		t.Error("codex -p is --profile, not --print")
	}
	if !hasPositionalPrompt(kindCodex, []string{"codex", "exec", "-o", "f", "hi"}) {
		t.Error("the codex prompt positional was missed")
	}
	if hasPositionalPrompt(kindCodex, []string{"codex", "exec", "-o", "f"}) {
		t.Error("-o's value and the exec subcommand are not a prompt")
	}
}

func TestCodexChildEnv(t *testing.T) {
	t.Setenv("CODEX_HOME", "/elsewhere")
	t.Setenv("OPENAI_API_KEY", "sk-x")
	t.Setenv("ANTHROPIC_API_KEY", "keep")
	env := codexChildEnv("/homes/a@x.io")
	homes := 0
	for _, kv := range env {
		switch {
		case strings.HasPrefix(kv, "CODEX_HOME="):
			homes++
			if kv != "CODEX_HOME=/homes/a@x.io" {
				t.Errorf("inherited CODEX_HOME survived: %s", kv)
			}
		case strings.HasPrefix(kv, "OPENAI_API_KEY="):
			t.Error("OPENAI_API_KEY must not reach the child: it outranks the ChatGPT login")
		}
	}
	if homes != 1 {
		t.Errorf("want exactly one CODEX_HOME, got %d", homes)
	}
	if !slices.Contains(env, "ANTHROPIC_API_KEY=keep") {
		t.Error("unrelated variables must be left alone")
	}
}

// A session started through the proxy passes ANTHROPIC_BASE_URL on to exec; the proxy would then
// swap the child's own account for the active one.
func TestClaudeChildEnvDropsProxyBaseURL(t *testing.T) {
	t.Setenv("VIBEMON_PROXY_ADDR", "")
	cases := []struct {
		base string
		keep bool
	}{
		{"http://127.0.0.1:6661", false},
		{"http://localhost:6661/", false},
		{"http://127.0.0.1:8080", true}, // some other gateway the caller chose
		{"https://gateway.example", true},
	}
	for _, tc := range cases {
		t.Setenv("ANTHROPIC_BASE_URL", tc.base)
		kept := slices.Contains(claudeChildEnv("tok"), "ANTHROPIC_BASE_URL="+tc.base)
		if kept != tc.keep {
			t.Errorf("%s: kept = %v, want %v", tc.base, kept, tc.keep)
		}
	}
}

// The same for codex: an OPENAI_BASE_URL on the Codex proxy would swap the child's own account for
// the proxy's pick.
func TestCodexChildEnvDropsProxyBaseURL(t *testing.T) {
	t.Setenv("VIBEMON_CODEX_PROXY_ADDR", "")
	cases := []struct {
		base string
		keep bool
	}{
		{"http://127.0.0.1:6662/backend-api/codex", false},
		{"http://localhost:6662", false},
		{"http://127.0.0.1:6661", true}, // the Claude proxy is not codex's business
		{"https://api.openai.com/v1", true},
	}
	for _, tc := range cases {
		t.Setenv("OPENAI_BASE_URL", tc.base)
		kept := slices.Contains(codexChildEnv("/homes/a@x.io"), "OPENAI_BASE_URL="+tc.base)
		if kept != tc.keep {
			t.Errorf("%s: kept = %v, want %v", tc.base, kept, tc.keep)
		}
	}
}

// --ceiling is a usage percent: NaN, infinities and values outside (0, 100] are refused, since the
// pace pick shows is relative to it. (Review round 1: NaN made pick --json fail to encode.)
func TestParseExecArgsChecksTheCeiling(t *testing.T) {
	for _, bad := range []string{"NaN", "Inf", "-Inf", "0", "-5", "100.5"} {
		if _, err := parseExecArgs([]string{"--ceiling", bad, "--", "claude"}); err == nil {
			t.Errorf("--ceiling %s must be refused", bad)
		}
	}
	for _, good := range []string{"100", "90", "0.5"} {
		if _, err := parseExecArgs([]string{"--ceiling", good, "--", "claude"}); err != nil {
			t.Errorf("--ceiling %s: %v", good, err)
		}
	}
}
