# Build Stage
FROM golang:1.27.4 AS builder
WORKDIR /workspace
COPY pkg ./pkg
COPY services/pocv ./services/pocv
WORKDIR /workspace/services/pocv
RUN go mod download
RUN CGO_ENABLED=0 GOOS=linux go build -o /workspace/server ./cmd/server/main.go

# Run Stage (the SQL migrations are embedded in the binary via go:embed)
FROM gcr.io/distroless/static-debian12
WORKDIR /app
COPY --from=builder --chown=nonroot:nonroot /workspace/server .
USER nonroot:nonroot
ENTRYPOINT ["./server"]
