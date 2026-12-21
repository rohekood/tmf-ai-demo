# Build Stage
# Keep GO_VERSION equal to the go line in go.work (scripts/check-dockerfile-go-version.sh).
ARG GO_VERSION=1.26.2
FROM golang:${GO_VERSION} AS builder
# CMD_PATH selects which binary to build (server by default; mock-billing overrides it
# with ./cmd/mock-billing/main.go).
ARG CMD_PATH=./cmd/server/main.go
WORKDIR /workspace
COPY pkg ./pkg
COPY services/pocv ./services/pocv
WORKDIR /workspace/services/pocv
RUN go mod download
RUN CGO_ENABLED=0 GOOS=linux go build -o /workspace/server ${CMD_PATH}

# Run Stage (the SQL migrations are embedded in the binary via go:embed)
FROM gcr.io/distroless/static-debian12
WORKDIR /app
COPY --from=builder --chown=nonroot:nonroot /workspace/server .
USER nonroot:nonroot
ENTRYPOINT ["./server"]
