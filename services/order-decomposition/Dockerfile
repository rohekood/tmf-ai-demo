# Build Stage
# GO_VERSION: same major.minor as go.work, patch >= go.work (scripts/check-dockerfile-go-version.sh).
ARG GO_VERSION=1.26.7
FROM golang:${GO_VERSION} AS builder
WORKDIR /workspace
COPY pkg ./pkg
COPY services/order-decomposition ./services/order-decomposition
WORKDIR /workspace/services/order-decomposition
RUN go mod download
RUN CGO_ENABLED=0 GOOS=linux go build -o /workspace/server ./cmd/server/main.go

# Run Stage
FROM gcr.io/distroless/static-debian12
WORKDIR /app
COPY --from=builder --chown=nonroot:nonroot /workspace/server .
COPY --from=builder --chown=nonroot:nonroot /workspace/services/order-decomposition/internal/infrastructure/postgres/migrations ./internal/infrastructure/postgres/migrations
USER nonroot:nonroot
ENTRYPOINT ["./server"]
