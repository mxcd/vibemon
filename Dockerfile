# vibemon serve: distroless, non-root, nothing but the binary (plan V15). Accounts go in on stdin
# through `kubectl exec -i` / `docker exec -i` (vibemon capture --stdin, add-token, add-key,
# codex add --auth-stdin); there is no shell, no claude and no codex in the image.
FROM --platform=$BUILDPLATFORM golang:1.26 AS build
ARG TARGETOS TARGETARCH VERSION=dev
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
# The build stage cross-compiles, so both platforms build without emulation. The data directories
# are made here: the final stage has no shell to make them, and a resolver must never fall back to /.
RUN CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o /out/vibemon . \
 && mkdir -p -m 0700 /out/data/home /out/data/state /out/data/codex

FROM gcr.io/distroless/static-debian12:nonroot
# On the base image's PATH, so `kubectl exec ... vibemon <verb>` finds it.
COPY --from=build /out/vibemon /usr/local/bin/vibemon
COPY --from=build --chown=65532:65532 /out/data /data
ENV HOME=/data/home VIBEMON_STATE=/data/state VIBEMON_CODEX_HOMES=/data/codex \
    VIBEMON_CONFIG=/config/server.json
VOLUME /data
EXPOSE 6661 6663
USER 65532:65532
ENTRYPOINT ["/usr/local/bin/vibemon"]
CMD ["serve"]
