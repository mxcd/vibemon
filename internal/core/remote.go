package core

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// A Mac as a client of a vibemon server (plan, scope 4): Claude Code and codex send through the
// server's proxy with a user's API key (scope inference), and `vibemon remote` shows the server's
// accounts as the user may see them (scope read). The menu bar panel does not follow a server yet.

const remoteUsage = `usage: vibemon remote status | env
  VIBEMON_SERVER      the server's URL, https://vibemon.example.com
  VIBEMON_SERVER_KEY  an API key of yours: scope read for status, inference for what env prints`

func cmdRemote(args []string) error {
	key := os.Getenv("VIBEMON_SERVER_KEY")
	if len(args) != 1 || os.Getenv("VIBEMON_SERVER") == "" || key == "" {
		return errors.New(remoteUsage)
	}
	server, err := serverURL(os.Getenv("VIBEMON_SERVER"))
	if err != nil {
		return err
	}
	switch args[0] {
	case "env":
		fmt.Print(remoteEnv(server))
		return nil
	case "status":
		return remoteStatus(os.Stdout, server, key)
	}
	return errors.New(remoteUsage)
}

// remoteEnv is what a shell sets for Claude Code and codex to send through the server; the key
// itself stays in VIBEMON_SERVER_KEY.
func remoteEnv(server string) string {
	return fmt.Sprintf(`export ANTHROPIC_BASE_URL=%[1]s
export ANTHROPIC_API_KEY="$VIBEMON_SERVER_KEY"
# codex: a provider in ~/.codex/vibemon-remote.config.toml or on the command line
#   codex -c model_provider=vibemon -c 'model_providers.vibemon={name="vibemon",base_url="%[1]s/backend-api/codex",env_key="VIBEMON_SERVER_KEY",wire_api="responses"}'
`, server)
}

// serverURL is the server's base URL: https, or http on a loopback host only, since every request
// carries the API key (review round 1, finding 8).
func serverURL(raw string) (string, error) {
	u, err := url.Parse(strings.TrimSuffix(raw, "/"))
	if err != nil || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" || (u.Path != "" && u.Path != "/") {
		return "", fmt.Errorf("%q is no server URL: https://vibemon.example.com", raw)
	}
	switch u.Scheme {
	case "https":
	case "http":
		host := u.Hostname()
		if ip := net.ParseIP(host); host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("%s: plain http only to a loopback address; the key would travel in clear text", raw)
		}
	default:
		return "", fmt.Errorf("%q is no server URL: https://vibemon.example.com", raw)
	}
	return u.Scheme + "://" + u.Host, nil
}

// serverClient follows no redirect: a 3xx is an answer, never a second place the key goes.
var serverClient = &http.Client{
	Timeout:       2 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
}

type remoteOverview struct {
	Accounts []struct {
		Email string `json:"email"`
		Kind  string `json:"kind"`
		Error string `json:"error"`
		Usage *struct {
			Session Gauge `json:"session"`
			Weekly  Gauge `json:"weekly"`
		} `json:"usage"`
		LiveRuns int `json:"liveRuns"`
	} `json:"accounts"`
}

// remoteStatus prints the server's accounts the key's user may use, with their windows.
func remoteStatus(out io.Writer, server, key string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, server+"/api/v1/overview", nil)
	if err != nil {
		return err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	response, err := serverClient.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(response.Body, 4<<20))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", response.Status, strings.TrimSpace(string(raw)))
	}
	var overview remoteOverview
	if err := json.Unmarshal(raw, &overview); err != nil {
		return err
	}
	if len(overview.Accounts) == 0 {
		fmt.Fprintln(out, "no account of the server is yours or shared with you")
		return nil
	}
	for _, a := range overview.Accounts {
		line := fmt.Sprintf("  %-6s %-34s", a.Kind, a.Email)
		if a.Usage != nil {
			line += fmt.Sprintf(" 5h %3.0f%%  week %3.0f%%", a.Usage.Session.Percent, a.Usage.Weekly.Percent)
		}
		if a.LiveRuns > 0 {
			line += fmt.Sprintf("  %d live", a.LiveRuns)
		}
		if a.Error != "" {
			line += "  " + a.Error
		}
		fmt.Fprintln(out, line)
	}
	return nil
}
