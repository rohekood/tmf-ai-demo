// Command devissuer runs the dev-only local OIDC token issuer. LOCAL DEVELOPMENT
// AND TESTS ONLY: it mints tokens for anyone who can reach it. It is built from
// its own Dockerfile (Dockerfile.devissuer) and started only by the "dev-auth"
// docker compose profile; no Helm chart deploys it.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"tmf/services/self-service/bff/internal/devissuer"
	"tmf/services/self-service/bff/internal/logx"
)

// fatalf exits on an unrecoverable error; a variable so tests can observe it.
var fatalf = logx.Fatalf

func main() {
	logx.Init(os.Stdout)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Getenv); err != nil {
		fatalf("devissuer: %v", err)
	}
}

func env(getenv func(string) string, key, fallback string) string {
	if v := getenv(key); v != "" {
		return v
	}
	return fallback
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// run serves the issuer until ctx is cancelled. getenv is os.Getenv in main.
func run(ctx context.Context, getenv func(string) string) error {
	iss, err := devissuer.New(devissuer.Config{
		Issuer:        getenv("ISSUER_URL"),
		Audience:      env(getenv, "ISSUER_AUDIENCE", "http://localhost/api"),
		RolesClaimKey: getenv("ROLES_CLAIM_KEY"),
		EmailClaimKey: getenv("EMAIL_CLAIM_KEY"),
		// Comma-separated exact origins allowed to call /token from a browser (SPA dev login).
		AllowedOrigins: splitList(getenv("ISSUER_CORS_ORIGINS")),
	})
	if err != nil {
		return err
	}
	ln, err := net.Listen("tcp", ":"+env(getenv, "PORT", "9000"))
	if err != nil {
		return fmt.Errorf("listen: %w", err)
	}
	srv := &http.Server{Handler: iss.Handler(), ReadHeaderTimeout: 5 * time.Second}
	slog.Warn("DEV-ONLY token issuer listening: mints tokens for anyone, never deploy", "issuer_url", getenv("ISSUER_URL"), "addr", ln.Addr().String())

	stopped := make(chan struct{})
	go func() { _ = srv.Serve(ln); close(stopped) }() // Serve returns http.ErrServerClosed after Shutdown
	<-ctx.Done()
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx) // fails only on timeout; the process is exiting anyway
	<-stopped
	return nil
}
