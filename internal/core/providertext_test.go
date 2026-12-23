package core

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// echoed stands for a credential that a provider writes back into its refusal.
const echoed = "sk-ant-ort01-echoed"

func TestARefusalIsSaidByItsStatusAndAListedCode(t *testing.T) {
	cases := []struct {
		status     int
		body, want string
	}{
		{400, `{"error":"invalid_grant","error_description":"` + echoed + `"}`, "HTTP 400 invalid_grant"},
		{500, `{"type":"error","error":{"type":"api_error","message":"` + echoed + `"}}`, "HTTP 500 api_error"},
		{500, `{"error":{"type":"` + echoed + `","code":"insufficient_quota"}}`, "HTTP 500 insufficient_quota"},
		{500, `{"error":"` + echoed + `"}`, "HTTP 500"},
		{502, echoed, "HTTP 502"},
	}
	for _, tc := range cases {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(tc.status)
			io.WriteString(w, tc.body)
		}))
		var into struct{}
		for name, err := range map[string]error{
			"a refresh": postToken(server.URL, map[string]string{}, &into),
			"a call":    authGet(server.URL, "token", &into),
		} {
			if err == nil || strings.Contains(err.Error(), echoed) || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("%s answered %d %s: %v, want %q and nothing of the body", name, tc.status, tc.body, err, tc.want)
			}
		}
		server.Close()
	}
}

func TestAnAnswerThatDoesNotParseIsNotRepeated(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"expires_in":918273645546372819000}`)
	}))
	defer server.Close()
	var into tokenResponse
	for _, err := range []error{postToken(server.URL, map[string]string{}, &into), authGet(server.URL, "token", &into)} {
		if err == nil || strings.Contains(err.Error(), "918273645546372819000") {
			t.Errorf("%v", err)
		}
	}
}

func TestABenchReasonIsNeverTheProvidersText(t *testing.T) {
	now := time.Now()
	for body, want := range map[string]string{
		`{"error":{"type":"usage_limit_reached","message":"` + echoed + `"}}`: "usage limit",
		`{"error":{"type":"usage_not_included"}}`:                             "usage not included in the plan",
		`{"error":{"code":"insufficient_quota"}}`:                             "no quota left",
		fmt.Sprintf(`{"error":{"type":%q,"code":%q}}`, echoed, echoed):        "usage limit",
	} {
		resp := &http.Response{StatusCode: http.StatusTooManyRequests, Header: http.Header{}}
		if _, reason, limited := codexLimit(resp, []byte(body), now); !limited || reason != want {
			t.Errorf("%s: %q, want %q", body, reason, want)
		}
	}
	if got := limitName(echoed); got != "usage limit" {
		t.Errorf("an unlisted claim: %q", got)
	}
}

func TestALimitLineIsNamedByItsWindowOnly(t *testing.T) {
	for line, want := range map[string]string{
		"You've hit your session limit · resets 9:40am " + echoed: "session limit",
		"You've reached your Weekly limit " + echoed:              "weekly limit",
		"ERROR: You've hit your usage limit. " + echoed:           "usage limit",
		echoed + " out of credits":                                "usage limit",
	} {
		if got := limitWindow(line); got != want {
			t.Errorf("%q: %q, want %q", line, got, want)
		}
	}
}

func TestTheEndpointsAddressIsNotRepeated(t *testing.T) {
	_, err := placeCodexHome(t.TempDir(), true, echoed, "a@x.io")
	if err == nil || strings.Contains(err.Error(), echoed) {
		t.Errorf("%v", err)
	}
}
