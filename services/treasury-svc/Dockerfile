# ─── Stage 1: builder ─────────────────────────────────────────────────────────
FROM golang:1.25-alpine AS builder

RUN apk add --no-cache git ca-certificates

WORKDIR /build/treasury-svc

COPY eventing /build/eventing
# TR-05d4c: treasury's workload identity (mtlsclient) comes from the shared identity-envelope module.
COPY identity-envelope /build/identity-envelope
# TR-18b: the Banking domain's stable problem types (ZS-SVC-E-001 §4) come from the shared contract module.
COPY _contract /build/_contract
COPY treasury-svc/go.mod treasury-svc/go.sum ./
RUN go mod download

COPY treasury-svc/ ./

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" \
    -o /treasury-svc \
    ./cmd/server/

RUN CGO_ENABLED=0 GOOS=linux GOARCH=amd64 \
    go build -trimpath -ldflags="-s -w" \
    -o /healthcheck \
    ./cmd/healthcheck/

# ─── Stage 2: runtime ─────────────────────────────────────────────────────────
FROM gcr.io/distroless/static-debian12:nonroot

COPY --from=builder /treasury-svc /treasury-svc
COPY --from=builder /healthcheck /healthcheck

USER nonroot:nonroot

EXPOSE 8103

ENTRYPOINT ["/treasury-svc"]
