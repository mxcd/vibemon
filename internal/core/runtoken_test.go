package core

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// The vector of plan 6.1, pinned on holo's side too (phase 2 C5, RunToken): both must produce and
// accept this token byte for byte, or no session of the factory gets through.
func TestRunTokenSharedVector(t *testing.T) {
	const (
		keyID  = "9f2c4e7a1b3d5f60"
		secret = "c2VjcmV0LXNlY3JldC1zZWNyZXQtc2VjcmV0LXNlY3I"
		worker = "0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be001"
		token  = "vmr1.9f2c4e7a1b3d5f60.0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be001.1796158257.ixZpLCPN-xSPQ7awPsvO1MI12q9kpjkPx9plQJVcXPU"
	)
	expires := time.Unix(1796158257, 0)
	if got := signRunToken([]byte(secret), keyID, worker, expires); got != token {
		t.Fatalf("signRunToken:\n got %s\nwant %s", got, token)
	}
	h := http.Header{"Authorization": {"Bearer " + token}}
	got, reason := parseRunToken(h, map[string][]byte{keyID: []byte(secret)}, expires.Add(-time.Second))
	if reason != "" || got.KeyID != keyID || got.Worker != worker || !got.Expires.Equal(expires) {
		t.Fatalf("parseRunToken: %+v %q", got, reason)
	}
}

const (
	testKeyID  = "k1"
	testWorker = "0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be001"
)

var testSecret = []byte(strings.Repeat("s", 32))

func bearer(token string) http.Header { return http.Header{"Authorization": {"Bearer " + token}} }

func TestRunTokenRoundTrip(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	tok := signRunToken(testSecret, testKeyID, testWorker, now.Add(time.Hour))
	got, reason := parseRunToken(bearer(tok), map[string][]byte{testKeyID: testSecret, "other": []byte("x")}, now)
	if reason != "" || got.Worker != testWorker || got.KeyID != testKeyID || got.Expires.Unix() != now.Add(time.Hour).Unix() {
		t.Fatalf("%+v %q", got, reason)
	}
}

func TestRunTokenRefusals(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	secrets := map[string][]byte{testKeyID: testSecret}
	valid := signRunToken(testSecret, testKeyID, testWorker, now.Add(time.Hour))
	parts := strings.Split(valid, ".")
	flipped := []byte(valid)
	if flipped[len(flipped)-5] == 'A' {
		flipped[len(flipped)-5] = 'B'
	} else {
		flipped[len(flipped)-5] = 'A'
	}
	// The last of 43 characters carries 2 bits of the MAC and 4 that must be zero; setting one gives a
	// second spelling of the same MAC, which a strict decoder refuses.
	const alphabet = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789-_"
	last := strings.IndexByte(alphabet, valid[len(valid)-1])
	loose := valid[:len(valid)-1] + string(alphabet[last|1])
	for _, tc := range []struct {
		name   string
		header http.Header
		want   string
	}{
		{"no header", http.Header{}, "missing"},
		{"four parts", bearer(strings.Join(parts[:4], ".")), "malformed"},
		{"wrong version", bearer("vmr2." + strings.Join(parts[1:], ".")), "malformed"},
		{"worker id is no UUID", bearer(signRunToken(testSecret, testKeyID, "worker-1", now.Add(time.Hour))), "malformed"},
		{"worker id in upper case", bearer(signRunToken(testSecret, testKeyID, strings.ToUpper(testWorker), now.Add(time.Hour))), "malformed"},
		{"key id with a dot", http.Header{"X-Api-Key": {"vmr1.a.b." + strings.Join(parts[2:], ".")}}, "malformed"},
		{"expiry is no number", bearer(strings.Join([]string{parts[0], parts[1], parts[2], "-5", parts[4]}, ".")), "malformed"},
		{"mac is no base64url", bearer(strings.Join(append(parts[:4:4], "!!"), ".")), "malformed"},
		{"last character with padding bits set", bearer(loose), "malformed"},
		{"a bearer that is no run token", bearer("sk-ant-oat01-x"), "malformed"},
		{"unknown key id", bearer(signRunToken(testSecret, "k2", testWorker, now.Add(time.Hour))), "unknown-key"},
		{"mac of another secret", bearer(signRunToken([]byte(strings.Repeat("t", 32)), testKeyID, testWorker, now.Add(time.Hour))), "mac"},
		{"one flipped character", bearer(string(flipped)), "mac"},
		{"another worker under the same mac", bearer(strings.Join([]string{parts[0], parts[1], "0d4f6c1e-8a53-4c0b-9a57-5f1d2a7be002", parts[3], parts[4]}, ".")), "mac"},
		{"expiry in the past", bearer(signRunToken(testSecret, testKeyID, testWorker, now.Add(-time.Second))), "expired"},
		{"expiry is now", bearer(signRunToken(testSecret, testKeyID, testWorker, now)), "expired"},
		{"forged expired", bearer(signRunToken([]byte(strings.Repeat("t", 32)), testKeyID, testWorker, now.Add(-time.Hour))), "mac"},
	} {
		if _, got := parseRunToken(tc.header, secrets, now); got != tc.want {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Claude Code sends ANTHROPIC_AUTH_TOKEN as a bearer, ANTHROPIC_API_KEY as x-api-key, apiKeyHelper's
// value in both; codex sends CODEX_API_KEY as a bearer.
func TestRunTokenReadFromEitherHeader(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	secrets := map[string][]byte{testKeyID: testSecret}
	tok := signRunToken(testSecret, testKeyID, testWorker, now.Add(time.Hour))
	for name, h := range map[string]http.Header{
		"bearer":                  bearer(tok),
		"x-api-key":               {"X-Api-Key": {tok}},
		"both":                    {"Authorization": {"Bearer " + tok}, "X-Api-Key": {tok}},
		"a placeholder bearer":    {"Authorization": {"Bearer placeholder"}, "X-Api-Key": {tok}},
		"a run token beside junk": {"Authorization": {"Bearer " + tok}, "X-Api-Key": {"junk"}},
	} {
		if _, reason := parseRunToken(h, secrets, now); reason != "" {
			t.Errorf("%s: %q", name, reason)
		}
	}
}
