# Build Stage
# GO_VERSION: same major.minor as go.work, patch >= go.work (scripts/check-dockerfile-go-version.sh).
ARG GO_VERSION=1.26.7
FROM golang:${GO_VERSION} AS builder
WORKDIR /workspace
COPY pkg ./pkg
COPY services/customer-management ./services/customer-management
WORKDIR /workspace/services/customer-management
RUN go mod download
RUN CGO_ENABLED=0 GOOS=linux go build -o /workspace/server ./cmd/server
# Operator commands for the GDPR erasure (docs/ERASURE_RUNBOOK.md): replay after a restore, void a request.
RUN CGO_ENABLED=0 GOOS=linux go build -o /workspace/erasure-replay ./cmd/erasure-replay \
 && CGO_ENABLED=0 GOOS=linux go build -o /workspace/erasure-void ./cmd/erasure-void

# Run Stage
FROM gcr.io/distroless/static-debian12
WORKDIR /app
COPY --from=builder --chown=nonroot:nonroot /workspace/server .
COPY --from=builder --chown=nonroot:nonroot /workspace/erasure-replay /workspace/erasure-void ./
COPY --from=builder --chown=nonroot:nonroot /workspace/services/customer-management/internal/infrastructure/postgres/migrations ./internal/infrastructure/postgres/migrations
USER nonroot:nonroot
EXPOSE 8080
ENTRYPOINT ["./server"]
