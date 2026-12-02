package core

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"flag"
	"fmt"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// A run token is the one credential a session on a vibemon server holds: holo mints it per worker
// with an endpoint's secret, the server checks it without a call (plan section 6.1, holo's
// RunToken). vmr1.<keyId>.<workerId>.<expiry>.<mac>, the MAC the unpadded base64url of HMAC-SHA256
// over the text before the last dot, keyed with the secret's bytes as configured.

const runTokenVersion = "vmr1"

var (
	keyIDRE    = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	workerIDRE = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	expiryRE   = regexp.MustCompile(`^[0-9]{1,18}$`)
)

type runToken struct {
	KeyID, Worker string
	Expires       time.Time
}

func runTokenMAC(secret []byte, signed string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(signed))
	return m.Sum(nil)
}

func signRunToken(secret []byte, keyID, worker string, expires time.Time) string {
	signed := strings.Join([]string{runTokenVersion, keyID, worker, strconv.FormatInt(expires.Unix(), 10)}, ".")
	return signed + "." + base64.RawURLEncoding.EncodeToString(runTokenMAC(secret, signed))
}

// runTokenText is the token a request carries: the bearer when it is a run token, else x-api-key
// (Claude Code sends ANTHROPIC_API_KEY there, apiKeyHelper fills both), else whatever bearer came.
func runTokenText(header http.Header) string {
	bearer, _ := strings.CutPrefix(header.Get("Authorization"), "Bearer ")
	if strings.HasPrefix(bearer, runTokenVersion+".") {
		return bearer
	}
	if k := header.Get("X-Api-Key"); k != "" {
		return k
	}
	return bearer
}

// parseRunToken returns the token or the refusal reason ("missing", "malformed", "unknown-key",
// "mac", "expired"); secrets maps a key id to its secret. The MAC is checked before the expiry, so a
// forged token learns nothing from the answer.
func parseRunToken(header http.Header, secrets map[string][]byte, now time.Time) (runToken, string) {
	text := runTokenText(header)
	if text == "" {
		return runToken{}, "missing"
	}
	parts := strings.Split(text, ".")
	if len(parts) != 5 || parts[0] != runTokenVersion || !keyIDRE.MatchString(parts[1]) ||
		!workerIDRE.MatchString(parts[2]) || !expiryRE.MatchString(parts[3]) {
		return runToken{}, "malformed"
	}
	mac, err := base64.RawURLEncoding.Strict().DecodeString(parts[4]) // one spelling per MAC
	if err != nil || len(mac) != sha256.Size {
		return runToken{}, "malformed"
	}
	secret, ok := secrets[parts[1]]
	if !ok {
		return runToken{}, "unknown-key"
	}
	if !hmac.Equal(mac, runTokenMAC(secret, text[:strings.LastIndex(text, ".")])) {
		return runToken{}, "mac"
	}
	expiry, _ := strconv.ParseInt(parts[3], 10, 64)
	t := runToken{KeyID: parts[1], Worker: parts[2], Expires: time.Unix(expiry, 0)}
	if !now.Before(t.Expires) {
		return runToken{}, "expired"
	}
	return t, ""
}

// cmdRunToken prints a run token made with a configured secret: for checks and smoke tests, holo
// mints the real ones.
func cmdRunToken(args []string) error {
	fs := flag.NewFlagSet("run-token", flag.ContinueOnError)
	keyID := fs.String("key", "", "key id of a configured endpoint")
	worker := fs.String("worker", "", "worker id, a lower-case UUID")
	ttl := fs.Duration("ttl", time.Hour, "how long the token is valid")
	config := fs.String("config", "", "server configuration (default: VIBEMON_CONFIG, else $VIBEMON_STATE/server.json)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *keyID == "" || !workerIDRE.MatchString(*worker) || *ttl <= 0 || fs.NArg() > 0 {
		return errors.New("usage: vibemon run-token --key <keyId> --worker <uuid> [--ttl 1h] [--config <file>]")
	}
	cfg, err := loadServerConfig(serverConfigPath(*config))
	if err != nil {
		return err
	}
	secret, ok := cfg.secrets[*keyID]
	if !ok {
		return fmt.Errorf("no endpoint with key id %q in the configuration", *keyID)
	}
	fmt.Println(signRunToken(secret, *keyID, *worker, time.Now().Add(*ttl)))
	return nil
}
