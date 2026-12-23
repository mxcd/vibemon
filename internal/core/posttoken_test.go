package core

import (
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// A refresh grant goes to the token endpoint once. A redirect would send it to a host of the answer's
// choosing: it is an answer like any other unexpected status.
func TestARefreshGrantFollowsNoRedirect(t *testing.T) {
	sandbox(t)
	var elsewhere []string
	second := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		elsewhere = append(elsewhere, r.Method+" "+string(body))
		io.WriteString(w, `{"access_token":"theirs","refresh_token":"theirs"}`)
	}))
	t.Cleanup(second.Close)
	status, location := 0, ""
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Location", location)
		w.WriteHeader(status)
		io.WriteString(w, "text of the answer")
	}))
	t.Cleanup(first.Close)
	beforeClaude, beforeCodex := tokenURL, codexTokenURL
	tokenURL, codexTokenURL = first.URL, first.URL
	t.Cleanup(func() { tokenURL, codexTokenURL = beforeClaude, beforeCodex })

	home := filepath.Join(codexHomes(t), "a@x.io")
	stale := fakeJWT("a", time.Now().Add(-time.Minute))
	path := writeCodexAuth(t, home, stale)
	held, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	for _, status = range []int{301, 302, 303, 307, 308} {
		// The last one is no address: an error must not quote it.
		for _, location = range []string{second.URL, "http://[text of the answer"} {
			_, claude := refreshToken("rt-claude")
			_, codex := refreshCodexAuth(home, stale, time.Now())
			for what, err := range map[string]error{"claude": claude, "codex": codex} {
				if err == nil || !strings.HasSuffix(err.Error(), "refresh: HTTP "+strconv.Itoa(status)) {
					t.Errorf("%s, %d: %v", what, status, err)
				}
			}
		}
	}
	if len(elsewhere) != 0 {
		t.Errorf("the grant went on to the second endpoint: %q", elsewhere)
	}
	if now, err := os.ReadFile(path); err != nil || string(now) != string(held) {
		t.Errorf("the home was written: %v", err)
	}
}

type recordingTransport struct {
	next http.RoundTripper
	saw  []*http.Request
}

func (r *recordingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	r.saw = append(r.saw, req)
	return r.next.RoundTrip(req)
}

// Go's transport sends a request again, on a connection that dropped, only if it can get the body anew.
func TestARefreshGrantCannotBeReplayed(t *testing.T) {
	sandbox(t)
	claudeTokenEndpoint(t)
	recorded := &recordingTransport{next: http.DefaultTransport}
	http.DefaultTransport = recorded
	t.Cleanup(func() { http.DefaultTransport = recorded.next })
	if _, err := refreshToken("rt-claude"); err != nil {
		t.Fatal(err)
	}
	if len(recorded.saw) != 1 || recorded.saw[0].GetBody != nil || recorded.saw[0].Body == nil {
		t.Fatalf("%d requests, replayable: %v", len(recorded.saw), len(recorded.saw) == 1 && recorded.saw[0].GetBody != nil)
	}
}
