# public-ai-svc (Suivo R0). Build context is this service directory only:
#   docker build -t public-ai-svc services/public-ai-svc
# The image contains the server, the healthcheck probe and the kbctl operator
# tool. It contains no fixtures, keys or secrets.
FROM golang:1.27-alpine@sha256:116c17d8c68fa18fe4d06e6701246279c4640780f2b45d91282fa33b3bc8e3b1 AS builder
# go.mod pins toolchain go1.27.5 (standard-library security fixes). The
# digest-pinned builder image ships exactly go1.27.5 (GOLANG_VERSION), so the
# build never downloads a toolchain: GOTOOLCHAIN=local fails instead of
# fetching if the two ever disagree. Bump both together.
ENV GOTOOLCHAIN=local

WORKDIR /app

COPY go.mod go.sum ./
RUN go mod download

COPY . .

ARG GIT_SHA=unknown
RUN CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w -X main.gitSHA=${GIT_SHA}" -o /out/server ./cmd/server && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o /out/healthcheck ./cmd/healthcheck && \
    CGO_ENABLED=0 GOOS=linux go build -trimpath -ldflags "-s -w" -o /out/kbctl ./cmd/kbctl

FROM alpine:3.22@sha256:2e0b81d60597f449baa56dc25d355367869d2dca4cd57e866f1e2b52af3eb55f

# The pinned alpine digest predates the openssl 3.5.9-r2 fix
# (CVE-2026-124709, QUIC memory-leak DoS). Upgrade the base packages before
# adding anything so the image ships the fixed libcrypto3/libssl3.
RUN apk --no-cache upgrade && apk --no-cache add ca-certificates && adduser -D -H -u 10001 publicai

WORKDIR /app
COPY --from=builder /out/server /out/healthcheck /out/kbctl /app/

USER 10001
EXPOSE 8080
ENV PUBLIC_AI_HTTP_ADDR=:8080

HEALTHCHECK --interval=15s --timeout=3s --start-period=10s --retries=3 CMD ["/app/healthcheck"]

ENTRYPOINT ["/app/server"]
