# GO_VERSION: same major.minor as go.work, patch >= go.work (scripts/check-dockerfile-go-version.sh).
ARG GO_VERSION=1.26.7
FROM golang:${GO_VERSION} AS builder

WORKDIR /workspace

# Copy monorepo dependencies and service source
COPY pkg ./pkg
COPY services/self-service/bff ./services/self-service/bff

WORKDIR /workspace/services/self-service/bff

RUN go mod download

# Build the application
RUN CGO_ENABLED=0 GOOS=linux go build -o /workspace/bff ./cmd/server/main.go

# Final stage
FROM gcr.io/distroless/static-debian12

WORKDIR /app

COPY --from=builder /workspace/bff .

EXPOSE 8080

CMD ["./bff"]
