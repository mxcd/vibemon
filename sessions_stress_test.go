package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// Parallel sessions, every parked token always about to expire, the login switched back and forth
// under vault.lock. The token endpoint counts refreshes of the refresh token that sits in the
// keychain at that moment (rule 3) and refreshes of a refresh token it has already rotated. Written
// by the review of round 1; with the check that the account is still parked removed, it counts
// about 30 refreshes of the keychain's own token per run.
func TestSessionRefreshNeverRacesASwitch(t *testing.T) {
	base := sessionProxy(t).base
	proxyTokenTTL = 15 * time.Millisecond
	var n, active, reused atomic.Int32
	var mu sync.Mutex
	spent := map[string]bool{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var grant map[string]string
		_ = json.NewDecoder(r.Body).Decode(&grant)
		rt := grant["refresh_token"]
		if cc, err := ccOAuth(); err == nil && cc.RefreshToken == rt {
			active.Add(1)
		}
		mu.Lock()
		if spent[rt] {
			reused.Add(1)
		}
		spent[rt] = true
		mu.Unlock()
		i := n.Add(1)
		fmt.Fprintf(w, `{"access_token":"T%d","refresh_token":"R%d","expires_in":60}`, i, i)
	}))
	t.Cleanup(srv.Close)
	old := tokenURL
	tokenURL = srv.URL
	t.Cleanup(func() { tokenURL = old })

	unlock := lockVault()
	v, _ := loadVault()
	soon := time.Now().Add(time.Minute).UnixMilli()
	v["uuid-b"].OAuth.ExpiresAt, v["uuid-b"].OAuth.RefreshToken = soon, "B-R0"
	v["uuid-c"].OAuth.ExpiresAt, v["uuid-c"].OAuth.RefreshToken = soon, "C-R0"
	v["uuid-c"].UserID = "user-c"
	if err := saveVault(v); err != nil {
		t.Fatal(err)
	}
	unlock()

	stop := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		keys := []string{"uuid-b", "uuid-c", "uuid-a"}
		for i := 0; ; i++ {
			select {
			case <-stop:
				return
			default:
			}
			unlock := lockVault()
			if v, err := loadVault(); err == nil {
				_ = switchTo(v, keys[i%len(keys)])
			}
			unlock()
			time.Sleep(3 * time.Millisecond)
		}
	}()
	var reqs sync.WaitGroup
	var bad atomic.Int32
	for g := 0; g < 8; g++ {
		reqs.Add(1)
		go func() {
			defer reqs.Done()
			for i := 0; i < 40; i++ {
				req, _ := http.NewRequest("POST", base+"/v1/messages", nil)
				req.Header.Set("X-Claude-Code-Session-Id", fmt.Sprintf("s%d-%d", g, i%5))
				resp, err := http.DefaultClient.Do(req)
				if err != nil {
					bad.Add(1)
					continue
				}
				io.Copy(io.Discard, resp.Body)
				resp.Body.Close()
			}
		}()
	}
	reqs.Wait()
	close(stop)
	wg.Wait()
	t.Logf("refreshes %d, of the token in the keychain %d, of an already rotated token %d, failed requests %d", n.Load(), active.Load(), reused.Load(), bad.Load())
	if active.Load() > 0 || reused.Load() > 0 {
		t.Errorf("rule 3 or double refresh: active %d, reused %d", active.Load(), reused.Load())
	}
}
