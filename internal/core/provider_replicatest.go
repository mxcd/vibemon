//go:build replicatest

package core

import (
	"net/url"
	"os"
	"strings"
)

// A binary of the process tests talks to no provider: every one of them is the stand-in that
// VIBEMON_TEST_PROVIDER names, on the loopback interface or under a name only a cluster resolves
// (".svc"), and without it an address nothing listens on.
func init() {
	stand, err := url.Parse(os.Getenv("VIBEMON_TEST_PROVIDER"))
	if err != nil || stand.Scheme != "http" || !isStandInHost(stand.Hostname()) {
		stand = &url.URL{Scheme: "http", Host: "127.0.0.1:1"}
	}
	base := "http://" + stand.Host
	tokenURL, profileURL, usageURL = base+"/claude/token", base+"/claude/profile", base+"/claude/usage"
	codexTokenURL, codexUsageURL = base+"/codex/token", base+"/codex/usage"
	upstream := &url.URL{Scheme: "http", Host: stand.Host}
	anthropicAPI, openaiAPI, chatgptAPI = upstream, upstream, upstream
}

func isStandInHost(host string) bool {
	return host == "127.0.0.1" || strings.HasSuffix(host, ".svc")
}
