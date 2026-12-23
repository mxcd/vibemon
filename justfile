bin := "vibemon"
prefix := env_var('HOME') / ".local/bin"
plist := env_var('HOME') / "Library/LaunchAgents/com.mxcd.vibemon.plist"
unit := config_directory() / "systemd/user/vibemon.service"
state := env('VIBEMON_STATE', config_directory() / "vibemon") # stateDir() on Linux
version := `git describe --tags --always --dirty 2>/dev/null || echo dev`

# Matches the SDK the Wails objc files are built against; without it the linker warns on every build.
export MACOSX_DEPLOYMENT_TARGET := "26.0"

default:
    @just --list

build:
    go build -ldflags "-X github.com/mxcd/vibemon/internal/core.version={{version}}" -o {{bin}} ./cmd/vibemon

test:
    go test ./...

# gofmt lists the files it would change; a listed file or a parse error (a darwin-only file is not
# compiled on Linux) fails the check. cmd and internal hold every Go file; . would walk web/'s
# node_modules.
check: test
    out=$(gofmt -l cmd internal) && [ -z "$out" ] || { printf '%s\n' "$out"; false; }
    # Only keychain_darwin.go may run security(1): its functions ask keychainOpen first. CI has no macOS job.
    ! grep -rlE --include='*.go' '/usr/bin/security|-generic-password' cmd internal | grep -v '^internal/core/keychain_darwin\.go$'
    go vet ./...

# sqlc: the repository's queries, generated against the SQLite schema (plan D3); the output is committed.
generate:
    go run github.com/sqlc-dev/sqlc/cmd/sqlc@v1.31.1 generate

# Fails when a query or migration changed and generate was not run.
generate-check: generate
    git diff --exit-code -- internal/repository/internal/sqlc internal/sharedstate/internal/sqlc

# The dashboard (web/): its TypeScript client from the API, then the build into internal/web/dist,
# which the binary embeds. The build output is committed, so a Go build needs no bun.
web-generate:
    go run ./cmd/generate

web-build:
    cd web && bun install --frozen-lockfile && bun run build

# Type-check, lint and unit-test the dashboard.
web-check:
    cd web && bun run check && bun run lint && bun run test

# Drive the dashboard in a headless browser against TestDashboardE2EServer (cmd/vibemon): the fake pool,
# the in-test IdP, SQLite. Needs bun and the web/ dependencies; a directory saves screenshots.
dashboard-e2e shots="":
    #!/usr/bin/env bash
    set -euo pipefail
    dir=$(mktemp -d)
    go test -c -o "$dir/vibemon.test" ./cmd/vibemon
    VIBEMON_DASHBOARD_E2E_ADDR_FILE="$dir/addr" "$dir/vibemon.test" -test.run '^TestDashboardE2EServer$' -test.v >"$dir/server.log" 2>&1 &
    pid=$!
    trap 'kill $pid 2>/dev/null || true; rm -rf "$dir"' EXIT
    for _ in $(seq 300); do [ -s "$dir/addr" ] && break; sleep 0.1; done
    [ -s "$dir/addr" ] || { cat "$dir/server.log" >&2; echo "dashboard-e2e: the server did not start" >&2; exit 1; }
    (cd web && bun e2e/dashboard.ts "$(cat "$dir/addr")" "{{shots}}")
    wait $pid || { cat "$dir/server.log" >&2; exit 1; }

# The container image of vibemon serve (docker/vibemon.Dockerfile: the dashboard, then the binary)
# for this machine's platform; CI builds amd64 and arm64 with docker. Apple's container CLI where it
# is installed (a Mac), docker everywhere else.
image:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v container >/dev/null; then build=(container build); else build=(docker build); fi
    "${build[@]}" -f docker/vibemon.Dockerfile --build-arg VERSION={{version}} -t vibemon:{{version}} .

# The alert rules of deploy/prometheus against their tests: promtool in a container (Apple's
# container CLI where it is installed, docker everywhere else, CI included).
rules-test:
    #!/usr/bin/env bash
    set -euo pipefail
    if command -v container >/dev/null; then run=(container run); else run=(docker run); fi
    "${run[@]}" --rm -v "$PWD/deploy/prometheus":/r:ro -w /r --entrypoint promtool prom/prometheus:v3.5.0 test rules rules_test.yml

run: build
    ./{{bin}}

# Stop a running instance (the menu bar app holds the keychain items open).
stop:
    -pkill -x {{bin}}

# Render the tray glyph and open it — the only way to judge icon.go's geometry.
[macos]
icon:
    #!/usr/bin/env bash
    set -euo pipefail
    out=$(mktemp -d)/vibemon-icon.png
    VIBEMON_ICON_OUT="$out" go test -run TestCRTIconPreview ./internal/core >/dev/null
    sips -z 264 264 "$out" --out "${out%.png}-8x.png" >/dev/null
    open "${out%.png}-8x.png"

# Render the dashboard with seeded accounts and two weeks of history, and open it in the browser
# (a static file: the live stream needs `just web-e2e`'s server).
[macos]
web-preview:
    #!/usr/bin/env bash
    set -euo pipefail
    dir=$(mktemp -d)
    cp internal/core/web/htmx.min.js "$dir/"
    VIBEMON_WEB_OUT="$dir/index.html" go test -run '^TestWebPreview$' ./internal/core >/dev/null
    open "$dir/index.html"

# Drive the dashboard in a headless browser against the seeded fixture (TestWebE2EServer: a random
# loopback port, sandboxed state, never the running app): range switch, a pushed row, a session in
# flight. Needs bun and an installed Playwright (PLAYWRIGHT_DIR); a directory saves screenshots.
web-e2e shots="":
    #!/usr/bin/env bash
    set -euo pipefail
    pw="${PLAYWRIGHT_DIR:-$HOME/riker/bridge/node_modules/playwright}"
    command -v bun >/dev/null || { echo "web-e2e: bun is not on PATH" >&2; exit 1; }
    [ -f "$pw/index.js" ] || { echo "web-e2e: no Playwright at $pw; point PLAYWRIGHT_DIR at a node_modules/playwright directory" >&2; exit 1; }
    dir=$(mktemp -d)
    go test -c -o "$dir/vibemon.test" ./internal/core
    VIBEMON_E2E_ADDR_FILE="$dir/addr" "$dir/vibemon.test" -test.run '^TestWebE2EServer$' -test.v >"$dir/server.log" 2>&1 &
    pid=$!
    trap 'kill $pid 2>/dev/null || true; rm -rf "$dir"' EXIT
    for _ in $(seq 100); do [ -s "$dir/addr" ] && break; sleep 0.1; done
    [ -s "$dir/addr" ] || { cat "$dir/server.log" >&2; echo "web-e2e: the fixture server did not start" >&2; exit 1; }
    PLAYWRIGHT_DIR="$pw" bun hack/web-e2e.ts "$(cat "$dir/addr")" "{{shots}}"
    wait $pid || { cat "$dir/server.log" >&2; exit 1; }

# Swap the binary in atomically, then restart. Stopping first raced KeepAlive: launchd relaunched the
# old binary before the copy landed.
[macos]
install: check build
    mkdir -p {{prefix}}
    cp {{bin}} {{prefix}}/.{{bin}}.new
    mv -f {{prefix}}/.{{bin}}.new {{prefix}}/{{bin}}
    launchctl kickstart -k gui/$(id -u)/com.mxcd.vibemon 2>/dev/null || pkill -x {{bin}} || true
    @echo "installed to {{prefix}}/{{bin}}"

# Start vibemon at login and keep it alive if it crashes.
[macos]
autostart: install
    mkdir -p "{{parent_directory(plist)}}"
    printf '%s\n' \
      '<?xml version="1.0" encoding="UTF-8"?>' \
      '<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">' \
      '<plist version="1.0"><dict>' \
      '  <key>Label</key><string>com.mxcd.vibemon</string>' \
      '  <key>ProgramArguments</key><array><string>{{prefix}}/{{bin}}</string></array>' \
      '  <key>RunAtLoad</key><true/>' \
      '  <key>KeepAlive</key><true/>' \
      '  <key>StandardOutPath</key><string>{{env_var("HOME")}}/Library/Logs/vibemon.log</string>' \
      '  <key>StandardErrorPath</key><string>{{env_var("HOME")}}/Library/Logs/vibemon.log</string>' \
      '</dict></plist>' > {{plist}}
    -launchctl bootout gui/$(id -u)/com.mxcd.vibemon 2>/dev/null
    launchctl bootstrap gui/$(id -u) {{plist}}
    @echo "vibemon will start at login — logs in ~/Library/Logs/vibemon.log"

[macos]
no-autostart:
    -launchctl bootout gui/$(id -u)/com.mxcd.vibemon
    -rm -f {{plist}}
    @echo "autostart removed"

# Quit the menu bar app first: a poll in flight would save the vault it loaded straight back.

# Forget every stored account. Does not touch Claude Code's own credentials.
[macos]
reset-vault:
    @[ -z "${VIBEMON_STATE:-}" ] || { echo "VIBEMON_STATE is set: a server's vault is the file vault.json in that directory" >&2; exit 1; }
    -security delete-generic-password -s vibemon-accounts
    @echo 'vault cleared: run vibemon capture to re-add accounts'

# --- Linux: the same recipes for a headless box. A bare vibemon runs the proxies, the usage monitor
# and the dashboard in the foreground; systemd --user keeps it alive (with linger, from boot on).

# Swap the binary in atomically, then restart the unit if it is running.
[linux]
install: check build
    mkdir -p {{prefix}}
    cp {{bin}} {{prefix}}/.{{bin}}.new
    mv -f {{prefix}}/.{{bin}}.new {{prefix}}/{{bin}}
    -systemctl --user try-restart vibemon.service
    @echo "installed to {{prefix}}/{{bin}}"

# Run vibemon as a systemd user unit, restarted whenever it exits; logs go to the journal.
[linux]
autostart: install
    mkdir -p "{{parent_directory(unit)}}"
    printf '%s\n' \
      '[Unit]' \
      'Description=vibemon: Claude Code auth proxies, usage monitor and dashboard' \
      '' \
      '[Service]' \
      'ExecStart={{prefix}}/{{bin}}' \
      'Restart=always' \
      'RestartSec=5' \
      '' \
      '[Install]' \
      'WantedBy=default.target' > "{{unit}}"
    systemctl --user daemon-reload
    systemctl --user enable --now vibemon.service
    @echo "vibemon runs as a systemd user unit: journalctl --user -u vibemon -f"

[linux]
no-autostart:
    -systemctl --user disable --now vibemon.service
    -rm -f "{{unit}}"
    -systemctl --user daemon-reload
    @echo "autostart removed"

# Runs under vault.lock (flock(1), the lock every vibemon vault write holds), so a poll in flight
# cannot save the vault it loaded straight back.

# Forget every stored account (the vault file). Claude Code's own credentials file is not touched.
[linux]
reset-vault:
    if [ -d "{{state}}" ]; then flock "{{state}}/vault.lock" rm -f "{{state}}/vault.json"; fi
    @echo 'vault cleared: run vibemon capture to re-add accounts'
