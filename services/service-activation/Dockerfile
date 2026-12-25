# Build Stage
# GO_VERSION: same major.minor as go.work, patch >= go.work (scripts/check-dockerfile-go-version.sh).
ARG GO_VERSION=1.26.7
FROM golang:${GO_VERSION} AS builder
WORKDIR /workspace
COPY pkg ./pkg
COPY services/service-activation ./services/service-activation
WORKDIR /workspace/services/service-activation
RUN go mod download
RUN CGO_ENABLED=0 GOOS=linux go build -o /workspace/server ./cmd/server

# Run Stage
FROM gcr.io/distroless/static-debian12
WORKDIR /app
COPY --from=builder --chown=nonroot:nonroot /workspace/server .
USER nonroot:nonroot
# The database migrations are embedded in the binary. The REST API and the probes share HTTP_PORT.
EXPOSE 8080
ENTRYPOINT ["./server"]
