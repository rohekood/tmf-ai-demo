package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// Auth issuer modes. Auth0 is the default and the only mode production uses.
const (
	// IssuerModeAuth0 trusts the Auth0 tenant in AUTH0_DOMAIN.
	IssuerModeAuth0 = "auth0"
	// IssuerModeLocal trusts the dev-only local token issuer at AUTH_ISSUER_URL.
	// It is for docker compose, smoke runs and tests; never set it in a chart.
	IssuerModeLocal = "local"
)

type Config struct {
	RabbitMQURL   string
	Auth0Domain   string
	Auth0Audience string
	// EmailClaimKey is the namespaced access-token claim the BFF reads the user's
	// email from. Must match the Auth0 Login Action's claim key.
	EmailClaimKey string
	// AuthIssuerMode is "auth0" (default) or "local" (AUTH_ISSUER_MODE).
	AuthIssuerMode string
	// AuthIssuerURL is the local issuer's base URL, used only in local mode.
	AuthIssuerURL string
	// WSAllowedOrigins are the exact browser origins (scheme://host[:port]) allowed
	// to open /ws/events and /ws/debug besides the BFF's own origin
	// (WS_ALLOWED_ORIGINS, comma separated). Empty = same-origin only.
	WSAllowedOrigins []string
	Port             string
}

func Load() *Config {
	cfg := &Config{
		RabbitMQURL:    getEnv("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/"),
		Auth0Domain:    getEnv("AUTH0_DOMAIN", "rohekood.eu.auth0.com"),
		Auth0Audience:  getEnv("AUTH0_AUDIENCE", "http://localhost/api"),
		EmailClaimKey:  getEnv("EMAIL_CLAIM_KEY", "https://tmf.rohekood.com/email"),
		AuthIssuerMode: getEnv("AUTH_ISSUER_MODE", ""),
		AuthIssuerURL:  getEnv("AUTH_ISSUER_URL", ""),
		Port:           getEnv("PORT", "8080"),
	}
	cfg.WSAllowedOrigins = splitList(getEnv("WS_ALLOWED_ORIGINS", ""))
	// An empty value (e.g. compose passing ${AUTH_ISSUER_MODE:-}) means the default.
	if cfg.AuthIssuerMode == "" {
		cfg.AuthIssuerMode = IssuerModeAuth0
	}
	return cfg
}

// IssuerURL returns the JWT issuer the BFF trusts: the Auth0 tenant, or the
// local dev issuer when AuthIssuerMode is "local".
func (c *Config) IssuerURL() string {
	if c.AuthIssuerMode == IssuerModeLocal {
		return c.AuthIssuerURL
	}
	return "https://" + c.Auth0Domain + "/"
}

// Validate rejects unsafe or inconsistent auth configuration. Local issuer mode
// is refused when a production marker is present: KUBERNETES_SERVICE_HOST (set
// by Kubernetes in every pod) or APP_ENV=production|prod.
func (c *Config) Validate() error {
	return c.validate(os.LookupEnv)
}

func (c *Config) validate(lookup func(string) (string, bool)) error {
	switch c.AuthIssuerMode {
	case IssuerModeAuth0:
		return nil
	case IssuerModeLocal:
	default:
		return fmt.Errorf("AUTH_ISSUER_MODE %q is not supported (use %q or %q)", c.AuthIssuerMode, IssuerModeAuth0, IssuerModeLocal)
	}
	if _, ok := lookup("KUBERNETES_SERVICE_HOST"); ok {
		return errors.New("AUTH_ISSUER_MODE=local is refused: running in Kubernetes (KUBERNETES_SERVICE_HOST is set)")
	}
	if env, _ := lookup("APP_ENV"); isProduction(env) {
		return fmt.Errorf("AUTH_ISSUER_MODE=local is refused: APP_ENV=%s", env)
	}
	u, err := url.Parse(c.AuthIssuerURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("AUTH_ISSUER_URL %q must be an absolute http(s) URL when AUTH_ISSUER_MODE=local", c.AuthIssuerURL)
	}
	return nil
}

func isProduction(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "production", "prod":
		return true
	}
	return false
}

func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}

// splitList splits a comma separated list, dropping blanks.
func splitList(v string) []string {
	var out []string
	for _, p := range strings.Split(v, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}
