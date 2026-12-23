package core

import (
	"strings"
	"testing"

	"github.com/mxcd/vibemon/internal/state"
)

func TestParseReadsAllThatIsStored(t *testing.T) {
	t.Parallel()
	good := func() (documents, logins, runs map[string][]byte) {
		return map[string][]byte{
				state.DocumentVault:       []byte(`{"made-up":{"email":"made-up@example.com"}}`),
				state.DocumentFleet:       []byte(`{"usage":{}}`),
				state.DocumentPreferences: []byte(`{}`),
				"meter":                   []byte(`{"spend":{}}`),
			}, map[string][]byte{"made-up": []byte(`{"accessToken":"a"}`), "codex:made-up@example.com": []byte(`{"tokens":{}}`)},
			map[string][]byte{"run-1": []byte(`{}`)}
	}
	serve := &Serve{}
	documents, logins, runs := good()
	if err := serve.Parse(documents, logins, runs); err != nil {
		t.Fatal(err)
	}
	if err := serve.Parse(map[string][]byte{state.DocumentVault: nil}, nil, nil); err != nil {
		t.Fatalf("an empty vault: %v", err)
	}
	for name, at := range map[string]func(documents, logins, runs map[string][]byte) (map[string][]byte, string){
		"the vault":       func(d, _, _ map[string][]byte) (map[string][]byte, string) { return d, state.DocumentVault },
		"the fleet":       func(d, _, _ map[string][]byte) (map[string][]byte, string) { return d, state.DocumentFleet },
		"the preferences": func(d, _, _ map[string][]byte) (map[string][]byte, string) { return d, state.DocumentPreferences },
		"the meter":       func(d, _, _ map[string][]byte) (map[string][]byte, string) { return d, "meter" },
		"a Claude login":  func(_, l, _ map[string][]byte) (map[string][]byte, string) { return l, "made-up" },
		"a Codex login": func(_, l, _ map[string][]byte) (map[string][]byte, string) {
			return l, "codex:made-up@example.com"
		},
		"a run": func(_, _, r map[string][]byte) (map[string][]byte, string) { return r, "run-1" },
	} {
		documents, logins, runs := good()
		stored, key := at(documents, logins, runs)
		stored[key] = []byte(`"odd"`)
		if err := serve.Parse(documents, logins, runs); err == nil || !strings.Contains(err.Error(), "does not parse") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
