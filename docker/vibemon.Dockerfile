# vibemon serve as a container image (linux/amd64 and linux/arm64). Build context is the repository
# root: docker build -f docker/vibemon.Dockerfile .
# The dashboard is built with bun, the binary cross-compiled without cgo (SQLite is pure Go), and
# both land in a distroless image without a shell that runs as a numeric non-root user.

FROM --platform=$BUILDPLATFORM oven/bun:1 AS web
WORKDIR /src/web
COPY web/package.json web/bun.lock ./
RUN bun install --frozen-lockfile
COPY web/ ./
RUN bun run build

FROM --platform=$BUILDPLATFORM golang:1.26 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY cmd/ cmd/
COPY internal/ internal/
COPY --from=web /src/internal/web/dist internal/web/dist
ARG VERSION=dev
ARG TARGETOS
ARG TARGETARCH
RUN --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=${TARGETOS} GOARCH=${TARGETARCH} \
    go build -trimpath -ldflags "-s -w -X github.com/mxcd/vibemon/internal/core.version=${VERSION}" -o /out/vibemon ./cmd/vibemon \
 && mkdir -p /out/data/home /out/data/state /out/data/codex

FROM gcr.io/distroless/static-debian12:nonroot
# On the base image's PATH, so `kubectl exec -i deploy/vibemon -- vibemon ...` finds it.
COPY --from=build /out/vibemon /usr/local/bin/vibemon
COPY --from=build --chown=65532:65532 /out/data /data
# The state directory holds the vault (vault.json, 0600), prefs, fleet, runs and history; the
# Codex homes hold the pooled ChatGPT logins. Both live on the volume.
ENV HOME=/data/home VIBEMON_STATE=/data/state VIBEMON_CODEX_HOMES=/data/codex VIBEMON_WEB=off \
    VIBEMON_LISTEN=:6661 VIBEMON_OPS_LISTEN=:6663
VOLUME /data
# 6661: the proxy, the dashboard and its API; 6663: /healthz, /readyz and /metrics, not for the ingress.
EXPOSE 6661 6663
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/vibemon"]
CMD ["serve"]
