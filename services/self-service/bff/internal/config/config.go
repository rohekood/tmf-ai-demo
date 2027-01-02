package config

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"strconv"
	"strings"

	"tmf/services/self-service/bff/internal/ratelimit"
)

// Auth issuer modes. Auth0 is the default and the only mode production uses.
const (
	// IssuerModeAuth0 trusts the Auth0 tenant in AUTH0_DOMAIN.
	IssuerModeAuth0 = "auth0"
	// IssuerModeLocal trusts the dev-only local token issuer at AUTH_ISSUER_URL.
	// It is for docker compose, smoke runs and tests; never set it in a chart.
	IssuerModeLocal = "local"
)

// Events queue modes (EVENTS_QUEUE_MODE): how the BFF receives the events it pushes to /ws/events.
const (
	// EventsQueueExclusive gives each replica its own exclusive, auto-delete,
	// server-named queue bound to the events exchanges: every replica receives every
	// event, so the BFF scales to any replica count. It is opt-in: it needs the
	// broker user to declare queues and bind them to the exchanges (configure rights,
	// which RABBITMQ_PASSIVE_DECLARE does not waive for the queue), and the
	// provisioned q.bff.events then has no consumer and must be removed or bounded.
	EventsQueueExclusive = "exclusive"
	// EventsQueueShared consumes the one shared durable queue q.bff.events, which
	// the broker topology provisions (the user needs no declare right). Each event
	// reaches one replica only, so use it with a single replica. It is the default.
	EventsQueueShared = "shared"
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
	// EventsQueueMode is "shared" (default) or "exclusive" (EVENTS_QUEUE_MODE).
	EventsQueueMode string
	// CreditPrecheckEnabled turns on the credit pre-check of the checkout
	// (CREDIT_PRECHECK_ENABLED, default true, owner decision 2026-12-28): the checkout asks Credit
	// Check before it submits the order and refuses when there is no answer (fail closed). Set it
	// to false to switch the pre-check off (no credit RPC), e.g. where credit-check is not deployed.
	CreditPrecheckEnabled bool
	creditPrecheckRaw     string
	// ProductInventoryURL is the base URL of Product Inventory's TMF637 API
	// (PRODUCT_INVENTORY_URL, default empty: off). The BFF serves a customer
	// their own products from it. Compose sets it; where Product Inventory is not deployed the
	// routes stay unregistered (404) instead of answering 502.
	ProductInventoryURL string
	// ProductInventoryClientID and ProductInventoryClientSecret are the BFF's service credential for
	// Product Inventory's API (PRODUCT_INVENTORY_CLIENT_ID / _SECRET): the OAuth2 client-credentials
	// grant of the issuer, for the scope product:read:any. The id is required whenever
	// ProductInventoryURL is set (Validate); the secret may be empty only for the
	// unauthenticated local issuer (Auth0 refuses the grant without it, which the BFF reports as a
	// 502 on the product routes).
	ProductInventoryClientID     string
	ProductInventoryClientSecret string
	// OrderManagementURL is the base URL of Order Management's TMF622 API (ORDER_MANAGEMENT_URL,
	// default empty: off). The BFF serves a customer their own order from it (the confirmation page).
	OrderManagementURL string
	// OrderManagementClientID and OrderManagementClientSecret are the BFF's service credential for
	// Order Management's API (ORDER_MANAGEMENT_CLIENT_ID / _SECRET): the OAuth2 client-credentials
	// grant of the issuer, for the scope order:read:any. The id is required whenever
	// OrderManagementURL is set (Validate); the secret may be empty only for the
	// unauthenticated local issuer (Auth0 refuses the grant without it, which the BFF reports as a
	// 502 on the order routes).
	OrderManagementClientID     string
	OrderManagementClientSecret string
	// AppointmentURL is the base URL of Appointment Management's TMF646 API (APPOINTMENT_URL, default
	// empty: off). The BFF offers a customer the free installation slots and books one for their own
	// order from it (the order confirmation page); it needs OrderManagementURL for the ownership check.
	AppointmentURL string
	// AppointmentClientID and AppointmentClientSecret are the BFF's service credential for
	// Appointment Management's API (APPOINTMENT_CLIENT_ID / _SECRET): the OAuth2 client-credentials
	// grant of the issuer, for the scopes appointment:read:any, appointment:create:any and appointment:update:any. The id is
	// required whenever AppointmentURL is set (Validate); the secret may be empty only for the
	// unauthenticated local issuer (Auth0 refuses the grant without it, which the BFF reports as a
	// 502 on the appointment routes).
	AppointmentClientID     string
	AppointmentClientSecret string
	// RecommendationURL is the base URL of Recommendation's TMF680 API (RECOMMENDATION_URL, default
	// empty: off). The BFF serves a customer their own up-sell and cross-sell offers from it
	// (GET /api/me/recommendations); where it is not deployed the route stays unregistered (404) and
	// the UI shows nothing. The API takes no credential yet (gap-025-recommendation-api-auth).
	RecommendationURL string
	// CustomerEngagementURL is the base URL of Customer Engagement's TMF681/TMF658 APIs
	// (CUSTOMER_ENGAGEMENT_URL, default empty: off). The BFF serves a customer their own
	// notifications and points balance from it (GET /api/me/notifications, /api/me/loyalty); where
	// it is not deployed the routes stay unregistered (404) and the UI hides the view.
	CustomerEngagementURL string
	// CustomerEngagementClientID and CustomerEngagementClientSecret are the BFF's service credential
	// for Customer Engagement's API (CUSTOMER_ENGAGEMENT_CLIENT_ID / _SECRET): the OAuth2
	// client-credentials grant of the issuer, for the scopes communication:read:any and
	// loyalty:read:any. The id is required whenever CustomerEngagementURL is set (Validate).
	CustomerEngagementClientID     string
	CustomerEngagementClientSecret string
	// Payment says how the shop's browser captures a payment method (PAYMENT_CAPTURE_*); see
	// PaymentCapture. The mock capture is refused in production unless allowed.
	Payment PaymentCapture
	// RateLimit holds the per-user / per-IP request limits (RATE_LIMIT_*; see
	// ratelimit.ParseEnv). Defaults apply for unset variables.
	RateLimit    ratelimit.Config
	rateLimitErr error
	Port         string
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
		// An empty value (e.g. compose passing ${EVENTS_QUEUE_MODE:-}) means the default.
		EventsQueueMode: getEnv("EVENTS_QUEUE_MODE", ""),
	}
	cfg.ProductInventoryURL = strings.TrimRight(getEnv("PRODUCT_INVENTORY_URL", ""), "/")
	cfg.ProductInventoryClientID = getEnv("PRODUCT_INVENTORY_CLIENT_ID", "")
	cfg.ProductInventoryClientSecret = getEnv("PRODUCT_INVENTORY_CLIENT_SECRET", "")
	cfg.OrderManagementURL = strings.TrimRight(getEnv("ORDER_MANAGEMENT_URL", ""), "/")
	cfg.OrderManagementClientID = getEnv("ORDER_MANAGEMENT_CLIENT_ID", "")
	cfg.OrderManagementClientSecret = getEnv("ORDER_MANAGEMENT_CLIENT_SECRET", "")
	cfg.AppointmentURL = strings.TrimRight(getEnv("APPOINTMENT_URL", ""), "/")
	cfg.AppointmentClientID = getEnv("APPOINTMENT_CLIENT_ID", "")
	cfg.AppointmentClientSecret = getEnv("APPOINTMENT_CLIENT_SECRET", "")
	cfg.RecommendationURL = strings.TrimRight(getEnv("RECOMMENDATION_URL", ""), "/")
	cfg.CustomerEngagementURL = strings.TrimRight(getEnv("CUSTOMER_ENGAGEMENT_URL", ""), "/")
	cfg.CustomerEngagementClientID = getEnv("CUSTOMER_ENGAGEMENT_CLIENT_ID", "")
	cfg.CustomerEngagementClientSecret = getEnv("CUSTOMER_ENGAGEMENT_CLIENT_SECRET", "")
	if cfg.EventsQueueMode == "" {
		cfg.EventsQueueMode = EventsQueueShared
	}
	cfg.Payment = loadPaymentCapture(getEnv)
	// Empty means the default, on. Unparsable is refused by Validate (the field stays false so
	// nothing runs on a value nobody understood).
	cfg.creditPrecheckRaw = getEnv("CREDIT_PRECHECK_ENABLED", "")
	cfg.CreditPrecheckEnabled = true
	if cfg.creditPrecheckRaw != "" {
		cfg.CreditPrecheckEnabled, _ = strconv.ParseBool(cfg.creditPrecheckRaw)
	}
	cfg.RateLimit, cfg.rateLimitErr = ratelimit.ParseEnv(os.LookupEnv)
	cfg.WSAllowedOrigins = splitList(getEnv("WS_ALLOWED_ORIGINS", ""))
	// An empty value (e.g. compose passing ${AUTH_ISSUER_MODE:-}) means the default.
	if cfg.AuthIssuerMode == "" {
		cfg.AuthIssuerMode = IssuerModeAuth0
	}
	return cfg
}

// EventsShared reports whether the BFF consumes the shared durable queue
// (EVENTS_QUEUE_MODE=shared, the default) instead of its own exclusive one.
func (c *Config) EventsShared() bool { return c.EventsQueueMode == EventsQueueShared }

// Validate rejects unsafe or inconsistent auth configuration. Local issuer mode
// is refused when a production marker is present: KUBERNETES_SERVICE_HOST (set
// by Kubernetes in every pod) or APP_ENV=production|prod.
func (c *Config) Validate() error {
	return c.validate(os.LookupEnv)
}

func (c *Config) validate(lookup func(string) (string, bool)) error {
	switch c.EventsQueueMode {
	case "", EventsQueueExclusive, EventsQueueShared: // empty = the default, shared
	default:
		return fmt.Errorf("EVENTS_QUEUE_MODE %q is not supported (use %q or %q)", c.EventsQueueMode, EventsQueueExclusive, EventsQueueShared)
	}
	if c.creditPrecheckRaw != "" {
		if _, err := strconv.ParseBool(c.creditPrecheckRaw); err != nil {
			return fmt.Errorf("CREDIT_PRECHECK_ENABLED %q is not a boolean (use true or false)", c.creditPrecheckRaw)
		}
	}
	if c.ProductInventoryURL != "" && c.ProductInventoryClientID == "" {
		return errors.New("PRODUCT_INVENTORY_CLIENT_ID is required when PRODUCT_INVENTORY_URL is set: Product Inventory only answers a bearer token")
	}
	if c.OrderManagementURL != "" && c.OrderManagementClientID == "" {
		return errors.New("ORDER_MANAGEMENT_CLIENT_ID is required when ORDER_MANAGEMENT_URL is set: Order Management only answers a bearer token")
	}
	if c.AppointmentURL != "" && c.AppointmentClientID == "" {
		return errors.New("APPOINTMENT_CLIENT_ID is required when APPOINTMENT_URL is set: Appointment Management only answers a bearer token")
	}
	if c.CustomerEngagementURL != "" && c.CustomerEngagementClientID == "" {
		return errors.New("CUSTOMER_ENGAGEMENT_CLIENT_ID is required when CUSTOMER_ENGAGEMENT_URL is set: Customer Engagement only answers a bearer token")
	}
	if c.rateLimitErr != nil {
		return fmt.Errorf("invalid rate limit configuration: %w", c.rateLimitErr)
	}
	if err := c.Payment.validate(lookup); err != nil {
		return err
	}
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

// TokenURL is the token endpoint of the issuer the BFF uses (Auth0's /oauth/token, or the local
// issuer's /token): where its service credential is exchanged for an access token.
func (c *Config) TokenURL() string {
	if c.AuthIssuerMode == IssuerModeLocal {
		return strings.TrimSuffix(c.AuthIssuerURL, "/") + "/token"
	}
	return "https://" + c.Auth0Domain + "/oauth/token"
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
