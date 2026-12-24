# vibemon serve as a container image (linux/amd64 and linux/arm64). Build context is the repository
# root: docker build -f docker/vibemon.Dockerfile .
# The dashboard is built with bun, the binary cross-compiled without cgo (SQLite is pure Go), and
# both land in a distroless image without a shell that runs as a numeric non-root user.
# Base images pinned by digest (the tag in the name for the reader); Dependabot or Renovate move them.

FROM --platform=$BUILDPLATFORM oven/bun:1@sha256:3aa040e5445efa09d75bb428a64ba50db13e2b3ac9b6b0c7f145615f62b2ee18 AS web
WORKDIR /src/web
COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile
COPY web/ ./
RUN bun run build

FROM --platform=$BUILDPLATFORM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY --from=web /src/internal/web/dist internal/web/dist
ARG VERSION=dev
# Build tags: empty for a release; test/kind builds with replicatest.
ARG GOTAGS=
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -tags "${GOTAGS}" -ldflags "-s -w -X github.com/mxcd/vibemon/internal/core.version=${VERSION}" -o /out/vibemon ./cmd/vibemon \
 && mkdir -p -m 0700 /out/data/home /out/data/state /out/data/codex

# The data directories are made in the build stage: the final one has no shell to make them.
FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
# On the base image's PATH, so `kubectl exec -i deploy/vibemon -- vibemon ...` finds it.
COPY --from=build /out/vibemon /usr/local/bin/vibemon
COPY --from=build --chown=65532:65532 /out/data /data
# The state directory holds the vault (vault.json, 0600), prefs, fleet, runs and history; the
# Codex homes hold the pooled ChatGPT logins. Both live on the volume. server.json (the proxy's
# bounds) is read from /config, a mount, when there is one. The loopback dashboard of the desktop is
# off: a server's dashboard is the Vue app on the public listener.
ENV HOME=/data/home VIBEMON_STATE=/data/state VIBEMON_CODEX_HOMES=/data/codex VIBEMON_WEB=off \
    VIBEMON_LISTEN=:6661 VIBEMON_OPS_LISTEN=:6663 VIBEMON_CONFIG=/config/server.json
VOLUME /data
# 6661: the proxy, the dashboard and its API; 6663: /healthz, /readyz and /metrics, not for the ingress.
EXPOSE 6661 6663
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/vibemon"]
CMD ["serve"]
