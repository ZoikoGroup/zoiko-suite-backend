# BUILD CONTEXT IS services/, NOT THIS DIRECTORY:
#   docker build -f obligation-tracking-svc/Dockerfile services/
# go.mod replaces zoiko.io/eventing with ../eventing (the shared event envelope), and
# Docker can only COPY from inside the build context. Dockerfile.dockerignore next to
# this file trims the context to the two directories the build reads.
FROM golang:1.25-alpine AS builder

# The same relative layout as services/, so the replace path resolves.
WORKDIR /build/obligation-tracking-svc

COPY eventing/ /build/eventing/
COPY obligation-tracking-svc/go.mod obligation-tracking-svc/go.sum ./
RUN go mod download

COPY obligation-tracking-svc/ ./

RUN CGO_ENABLED=0 GOOS=linux go build -o /server ./cmd/server
RUN CGO_ENABLED=0 GOOS=linux go build -o /healthcheck ./cmd/healthcheck

FROM alpine:3.19

RUN apk --no-cache add ca-certificates

WORKDIR /app

COPY --from=builder /server /app/server
COPY --from=builder /healthcheck /app/healthcheck

EXPOSE 8121

ENTRYPOINT ["/app/server"]
