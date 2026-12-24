# The stand-ins of test/kind/run.sh: identity provider, model provider and client in one program. Build
# context is the repository root.
FROM --platform=$BUILDPLATFORM golang:1.26@sha256:dd1390438221f8eeb6ac8d2c298a22a55a7212a09d2e66bee100f6103e036d62 AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY internal/ internal/
COPY test/ test/
RUN CGO_ENABLED=0 go build -trimpath -o /out/ ./test/kind/standin

FROM gcr.io/distroless/static-debian12:nonroot@sha256:afa5c872c891853ca7fcf1f12c3edb23f7eeef36189728842dd51042ff57f7ab
COPY --from=build /out/standin /
ENTRYPOINT ["/standin"]
