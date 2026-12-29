package config

import (
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoad(t *testing.T) {
	keys := []string{"RABBITMQ_URL", "AUTH0_DOMAIN", "AUTH0_AUDIENCE", "PORT"}
	originalValues := make(map[string]string, len(keys))
	originalPresence := make(map[string]bool, len(keys))
	for _, key := range keys {
		value, ok := os.LookupEnv(key)
		originalPresence[key] = ok
		if ok {
			originalValues[key] = value
		}
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
	}
	t.Cleanup(func() {
		for _, key := range keys {
			if !originalPresence[key] {
				if err := os.Unsetenv(key); err != nil {
					t.Fatalf("cleanup unset %s: %v", key, err)
				}
				continue
			}
			if err := os.Setenv(key, originalValues[key]); err != nil {
				t.Fatalf("cleanup restore %s: %v", key, err)
			}
		}
	})

	cfg := Load()

	if cfg.RabbitMQURL != "amqp://guest:guest@localhost:5672/" {
		t.Errorf("expected amqp://guest:guest@localhost:5672/, got %s", cfg.RabbitMQURL)
	}
	if cfg.Auth0Domain != "rohekood.eu.auth0.com" {
		t.Errorf("expected rohekood.eu.auth0.com, got %s", cfg.Auth0Domain)
	}
	if cfg.Auth0Audience != "http://localhost/api" {
		t.Errorf("expected http://localhost/api, got %s", cfg.Auth0Audience)
	}
	if cfg.Port != "8080" {
		t.Errorf("expected 8080, got %s", cfg.Port)
	}

	for key, value := range map[string]string{
		"RABBITMQ_URL":   "amqp://test:5672",
		"AUTH0_DOMAIN":   "test.auth0.com",
		"AUTH0_AUDIENCE": "test-audience",
		"PORT":           "9090",
	} {
		if err := os.Setenv(key, value); err != nil {
			t.Fatalf("set %s: %v", key, err)
		}
	}

	cfg2 := Load()

	if cfg2.RabbitMQURL != "amqp://test:5672" {
		t.Errorf("expected amqp://test:5672, got %s", cfg2.RabbitMQURL)
	}
	if cfg2.Auth0Domain != "test.auth0.com" {
		t.Errorf("expected test.auth0.com, got %s", cfg2.Auth0Domain)
	}
	if cfg2.Auth0Audience != "test-audience" {
		t.Errorf("expected test-audience, got %s", cfg2.Auth0Audience)
	}
	if cfg2.Port != "9090" {
		t.Errorf("expected 9090, got %s", cfg2.Port)
	}
}

func TestLoad_AuthIssuerDefaultsAndOverrides(t *testing.T) {
	t.Setenv("AUTH_ISSUER_MODE", "")
	t.Setenv("AUTH_ISSUER_URL", "")
	cfg := Load()
	if cfg.AuthIssuerMode != IssuerModeAuth0 || cfg.AuthIssuerURL != "" {
		t.Errorf("defaults = %q %q", cfg.AuthIssuerMode, cfg.AuthIssuerURL)
	}
	t.Setenv("AUTH_ISSUER_MODE", "local")
	t.Setenv("AUTH_ISSUER_URL", "http://token-issuer:9000/")
	cfg = Load()
	if cfg.AuthIssuerMode != IssuerModeLocal || cfg.AuthIssuerURL != "http://token-issuer:9000/" {
		t.Errorf("overrides = %q %q", cfg.AuthIssuerMode, cfg.AuthIssuerURL)
	}
}

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestValidate(t *testing.T) {
	// A real payment provider: the mock capture is itself refused with APP_ENV=production (payment_test.go).
	provider := PaymentCapture{Provider: "stripe", PublishableKey: "pk_live_x"}
	local := func(url string) *Config {
		return &Config{AuthIssuerMode: IssuerModeLocal, AuthIssuerURL: url, Payment: provider}
	}
	cases := []struct {
		name    string
		cfg     *Config
		env     map[string]string
		wantErr string
	}{
		{"auth0 default ok", &Config{AuthIssuerMode: IssuerModeAuth0}, nil, ""},
		{"auth0 ok even in kubernetes", &Config{AuthIssuerMode: IssuerModeAuth0, Payment: provider}, map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1", "APP_ENV": "production"}, ""},
		{"unknown mode", &Config{AuthIssuerMode: "oauth-mock"}, nil, "not supported"},
		{"local ok", local("http://token-issuer:9000/"), nil, ""},
		{"local ok in dev env", local("https://issuer.dev/"), map[string]string{"APP_ENV": "development"}, ""},
		{"local refused in kubernetes", local("http://token-issuer:9000/"), map[string]string{"KUBERNETES_SERVICE_HOST": "10.0.0.1"}, "Kubernetes"},
		{"local refused with APP_ENV=production", local("http://token-issuer:9000/"), map[string]string{"APP_ENV": "production"}, "APP_ENV=production"},
		{"local refused with APP_ENV=Prod padded", local("http://token-issuer:9000/"), map[string]string{"APP_ENV": " Prod "}, "APP_ENV"},
		{"local needs a url", local(""), nil, "AUTH_ISSUER_URL"},
		{"local rejects non-http url", local("ftp://x/"), nil, "AUTH_ISSUER_URL"},
		{"local rejects unparsable url", local("http://\x7f"), nil, "AUTH_ISSUER_URL"},
		{"local rejects host-less url", local("http:///path"), nil, "AUTH_ISSUER_URL"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.cfg.validate(env(tc.env))
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("unexpected error: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr)):
				t.Fatalf("error = %v, want containing %q", err, tc.wantErr)
			}
		})
	}
}

func TestValidate_UsesProcessEnvironment(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "10.0.0.1")
	cfg := &Config{AuthIssuerMode: IssuerModeLocal, AuthIssuerURL: "http://token-issuer:9000/"}
	if err := cfg.Validate(); err == nil {
		t.Fatal("local issuer mode must be refused when KUBERNETES_SERVICE_HOST is set")
	}
}

// The Helm charts must never configure the local issuer: Auth0 stays the only
// issuer outside local development.
func TestHelmChartsNeverEnableLocalIssuer(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..", "..", "releases", "charts")
	if _, err := os.Stat(root); err != nil {
		t.Fatalf("charts dir not found: %v", err)
	}
	scanned := 0
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		for _, banned := range []string{"AUTH_ISSUER_MODE", "AUTH_ISSUER_URL", "devissuer", "token-issuer"} {
			// credit-check's admin API takes its (real) issuer from AUTH_ISSUER_URL, the name that
			// service's apiauth uses; the BFF's local-issuer switch is AUTH_ISSUER_MODE, still banned
			// everywhere, as are the dev issuer's name and package.
			if banned == "AUTH_ISSUER_URL" && isCreditCheckIssuerFile(path) {
				continue
			}
			if strings.Contains(string(data), banned) {
				t.Errorf("%s mentions %q: the local dev issuer must never be configured in a chart", path, banned)
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if scanned == 0 {
		t.Fatal("no chart files scanned")
	}
}

// isCreditCheckIssuerFile reports whether path is one of the two credit-check chart files that
// may name AUTH_ISSUER_URL: its values.yaml (documentation) and templates/deployment.yaml (the
// env var itself). Nothing else under that chart, or any other chart, is exempt.
func isCreditCheckIssuerFile(path string) bool {
	p := filepath.ToSlash(path)
	return strings.HasSuffix(p, "/charts/credit-check/values.yaml") ||
		strings.HasSuffix(p, "/charts/credit-check/templates/deployment.yaml")
}

// The credit-check chart's default issuer must stay empty or https, so a dev issuer URL can
// never be committed as its default.
func TestCreditCheckChartDefaultIssuerIsEmptyOrHTTPS(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "releases", "charts", "credit-check", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if !strings.HasPrefix(trimmed, "authIssuerUrl:") {
			continue
		}
		v := strings.Trim(strings.TrimSpace(strings.SplitN(strings.TrimPrefix(trimmed, "authIssuerUrl:"), "#", 2)[0]), `"'`)
		if v != "" && !strings.HasPrefix(v, "https://") {
			t.Errorf("credit-check chart default authIssuerUrl = %q, must be empty or https", v)
		}
		return
	}
	t.Fatal("authIssuerUrl default not found in the credit-check chart values.yaml")
}

func TestLoad_WSAllowedOrigins(t *testing.T) {
	t.Setenv("WS_ALLOWED_ORIGINS", " http://localhost:5173, ,https://app.example.com ")
	got := Load().WSAllowedOrigins
	if len(got) != 2 || got[0] != "http://localhost:5173" || got[1] != "https://app.example.com" {
		t.Errorf("WSAllowedOrigins = %v", got)
	}
	t.Setenv("WS_ALLOWED_ORIGINS", "")
	if got := Load().WSAllowedOrigins; len(got) != 0 {
		t.Errorf("empty = same-origin only, got %v", got)
	}
}

func TestLoad_EventsQueueMode(t *testing.T) {
	t.Setenv("EVENTS_QUEUE_MODE", "")
	if cfg := Load(); cfg.EventsQueueMode != EventsQueueShared || !cfg.EventsShared() {
		t.Errorf("default = %q, shared %v; want shared", cfg.EventsQueueMode, cfg.EventsShared())
	}
	t.Setenv("EVENTS_QUEUE_MODE", "exclusive")
	if cfg := Load(); cfg.EventsQueueMode != EventsQueueExclusive || cfg.EventsShared() {
		t.Errorf("exclusive = %q, shared %v", cfg.EventsQueueMode, cfg.EventsShared())
	}
}

func TestValidate_EventsQueueMode(t *testing.T) {
	for mode, wantErr := range map[string]bool{"": false, "exclusive": false, "shared": false, "fanout": true} {
		cfg := &Config{AuthIssuerMode: IssuerModeAuth0, EventsQueueMode: mode}
		err := cfg.validate(env(nil))
		if (err != nil) != wantErr || (err != nil && !strings.Contains(err.Error(), "EVENTS_QUEUE_MODE")) {
			t.Errorf("mode %q: err = %v, wantErr %v", mode, err, wantErr)
		}
	}
}

func TestLoad_CreditPrecheckEnabled(t *testing.T) {
	for value, want := range map[string]bool{"": true, "false": false, "0": false, "true": true, "1": true, "bogus": false} {
		t.Setenv("CREDIT_PRECHECK_ENABLED", value)
		if cfg := Load(); cfg.CreditPrecheckEnabled != want {
			t.Errorf("CREDIT_PRECHECK_ENABLED=%q: enabled = %v, want %v", value, cfg.CreditPrecheckEnabled, want)
		}
	}
}

func TestValidate_CreditPrecheckEnabled(t *testing.T) {
	for value, wantErr := range map[string]bool{"": false, "true": false, "false": false, "yes please": true} {
		t.Setenv("CREDIT_PRECHECK_ENABLED", value)
		cfg := Load()
		cfg.AuthIssuerMode = IssuerModeAuth0
		err := cfg.validate(env(nil))
		if (err != nil) != wantErr || (err != nil && !strings.Contains(err.Error(), "CREDIT_PRECHECK_ENABLED")) {
			t.Errorf("value %q: err = %v, wantErr %v", value, err, wantErr)
		}
	}
}

func TestLoad_ProductInventoryURL(t *testing.T) {
	for _, tc := range []struct {
		set  bool
		env  string
		want string
	}{
		{false, "", ""}, // unset: off, so a cluster without Product Inventory has no routes
		{true, "http://pi:9/", "http://pi:9"},
		{true, "", ""}, // set but empty turns the BFF route off
	} {
		t.Setenv("PRODUCT_INVENTORY_URL", tc.env) // registers the restore
		if !tc.set {
			if err := os.Unsetenv("PRODUCT_INVENTORY_URL"); err != nil {
				t.Fatal(err)
			}
		}
		if got := Load().ProductInventoryURL; got != tc.want {
			t.Errorf("PRODUCT_INVENTORY_URL set=%v %q: got %q, want %q", tc.set, tc.env, got, tc.want)
		}
	}
}

func TestLoad_OrderManagementURL(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", ""}, // off by default
		{"http://om:9/", "http://om:9"},
	} {
		t.Setenv("ORDER_MANAGEMENT_URL", tc.env)
		if got := Load().OrderManagementURL; got != tc.want {
			t.Errorf("ORDER_MANAGEMENT_URL %q: got %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestLoad_AppointmentURL(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", ""}, // off by default
		{"http://appt:9/", "http://appt:9"},
	} {
		t.Setenv("APPOINTMENT_URL", tc.env)
		if got := Load().AppointmentURL; got != tc.want {
			t.Errorf("APPOINTMENT_URL %q: got %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestLoad_OrderManagementCredential(t *testing.T) {
	t.Setenv("ORDER_MANAGEMENT_CLIENT_ID", "")
	t.Setenv("ORDER_MANAGEMENT_CLIENT_SECRET", "")
	if cfg := Load(); cfg.OrderManagementClientID != "" || cfg.OrderManagementClientSecret != "" {
		t.Errorf("credential must be empty by default: %+v", cfg)
	}
	t.Setenv("ORDER_MANAGEMENT_CLIENT_ID", "bff")
	t.Setenv("ORDER_MANAGEMENT_CLIENT_SECRET", "s")
	if cfg := Load(); cfg.OrderManagementClientID != "bff" || cfg.OrderManagementClientSecret != "s" {
		t.Errorf("credential not read: %+v", cfg)
	}
}

func TestValidate_OrderManagementNeedsACredential(t *testing.T) {
	base := func(mode, id, secret string) *Config {
		return &Config{AuthIssuerMode: mode, AuthIssuerURL: "http://token-issuer:9000/", OrderManagementURL: "http://om:8080",
			OrderManagementClientID: id, OrderManagementClientSecret: secret}
	}
	for name, tc := range map[string]struct {
		cfg  *Config
		want string
	}{
		"no client id":         {base(IssuerModeAuth0, "", "s"), "ORDER_MANAGEMENT_CLIENT_ID"},
		"no client id (local)": {base(IssuerModeLocal, "", ""), "ORDER_MANAGEMENT_CLIENT_ID"},
		"auth0 without secret": {base(IssuerModeAuth0, "bff", ""), ""},
		"auth0 complete":       {base(IssuerModeAuth0, "bff", "s"), ""},
		"local without secret": {base(IssuerModeLocal, "bff", ""), ""},
		"off needs no id":      {&Config{AuthIssuerMode: IssuerModeAuth0}, ""},
	} {
		err := tc.cfg.validate(env(nil))
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want it to mention %s", name, err, tc.want)
		}
	}
}

func TestTokenURL(t *testing.T) {
	if got := (&Config{AuthIssuerMode: IssuerModeAuth0, Auth0Domain: "t.auth0.com"}).TokenURL(); got != "https://t.auth0.com/oauth/token" {
		t.Errorf("auth0 token URL = %s", got)
	}
	for _, issuer := range []string{"http://token-issuer:9000/", "http://token-issuer:9000"} {
		if got := (&Config{AuthIssuerMode: IssuerModeLocal, AuthIssuerURL: issuer}).TokenURL(); got != "http://token-issuer:9000/token" {
			t.Errorf("local token URL from %q = %s", issuer, got)
		}
	}
}

func TestLoad_RateLimitDefaultsAndOverrides(t *testing.T) {
	t.Setenv("RATE_LIMIT_USER_RPS", "")
	cfg := Load()
	if !cfg.RateLimit.Enabled || cfg.RateLimit.User.Rate <= 0 {
		t.Fatalf("defaults not applied: %+v", cfg.RateLimit)
	}
	if err := cfg.validate(env(nil)); err != nil {
		t.Fatalf("defaults refused: %v", err)
	}
	t.Setenv("RATE_LIMIT_USER_RPS", "7")
	t.Setenv("RATE_LIMIT_TRUSTED_PROXIES", "10.0.0.0/8")
	cfg = Load()
	if cfg.RateLimit.User.Rate != 7 || len(cfg.RateLimit.TrustedProxies) != 1 {
		t.Fatalf("overrides not read: %+v", cfg.RateLimit)
	}
}

func TestValidate_RateLimit(t *testing.T) {
	t.Setenv("RATE_LIMIT_IP_BURST", "0")
	cfg := Load()
	err := cfg.validate(env(nil))
	if err == nil || !strings.Contains(err.Error(), "RATE_LIMIT_IP_BURST") {
		t.Fatalf("validate = %v, want an error naming RATE_LIMIT_IP_BURST", err)
	}
}

func TestLoad_ProductInventoryCredential(t *testing.T) {
	t.Setenv("PRODUCT_INVENTORY_CLIENT_ID", "")
	t.Setenv("PRODUCT_INVENTORY_CLIENT_SECRET", "")
	if cfg := Load(); cfg.ProductInventoryClientID != "" || cfg.ProductInventoryClientSecret != "" {
		t.Errorf("credential must be empty by default: %+v", cfg)
	}
	t.Setenv("PRODUCT_INVENTORY_CLIENT_ID", "bff")
	t.Setenv("PRODUCT_INVENTORY_CLIENT_SECRET", "s")
	if cfg := Load(); cfg.ProductInventoryClientID != "bff" || cfg.ProductInventoryClientSecret != "s" {
		t.Errorf("credential not read: %+v", cfg)
	}
}

func TestValidate_ProductInventoryNeedsACredential(t *testing.T) {
	base := func(id string) *Config {
		return &Config{AuthIssuerMode: IssuerModeAuth0, ProductInventoryURL: "http://pi:8080", ProductInventoryClientID: id}
	}
	if err := base("").validate(env(nil)); err == nil || !strings.Contains(err.Error(), "PRODUCT_INVENTORY_CLIENT_ID") {
		t.Errorf("no client id: err = %v, want it to mention PRODUCT_INVENTORY_CLIENT_ID", err)
	}
	if err := base("bff").validate(env(nil)); err != nil {
		t.Errorf("with client id: unexpected error %v", err)
	}
	if err := (&Config{AuthIssuerMode: IssuerModeAuth0}).validate(env(nil)); err != nil {
		t.Errorf("off needs no id: %v", err)
	}
}

func TestLoad_AppointmentCredential(t *testing.T) {
	t.Setenv("APPOINTMENT_CLIENT_ID", "")
	t.Setenv("APPOINTMENT_CLIENT_SECRET", "")
	if cfg := Load(); cfg.AppointmentClientID != "" || cfg.AppointmentClientSecret != "" {
		t.Errorf("credential must be empty by default: %+v", cfg)
	}
	t.Setenv("APPOINTMENT_CLIENT_ID", "bff")
	t.Setenv("APPOINTMENT_CLIENT_SECRET", "s")
	if cfg := Load(); cfg.AppointmentClientID != "bff" || cfg.AppointmentClientSecret != "s" {
		t.Errorf("credential not read: %+v", cfg)
	}
}

func TestValidate_AppointmentNeedsACredential(t *testing.T) {
	base := func(mode, id, secret string) *Config {
		return &Config{AuthIssuerMode: mode, AuthIssuerURL: "http://token-issuer:9000/", AppointmentURL: "http://appt:8080",
			AppointmentClientID: id, AppointmentClientSecret: secret}
	}
	for name, tc := range map[string]struct {
		cfg  *Config
		want string
	}{
		"no client id":         {base(IssuerModeAuth0, "", "s"), "APPOINTMENT_CLIENT_ID"},
		"no client id (local)": {base(IssuerModeLocal, "", ""), "APPOINTMENT_CLIENT_ID"},
		"auth0 without secret": {base(IssuerModeAuth0, "bff", ""), ""},
		"auth0 complete":       {base(IssuerModeAuth0, "bff", "s"), ""},
		"off needs no id":      {&Config{AuthIssuerMode: IssuerModeAuth0}, ""},
	} {
		err := tc.cfg.validate(env(nil))
		switch {
		case tc.want == "" && err != nil:
			t.Errorf("%s: unexpected error %v", name, err)
		case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
			t.Errorf("%s: err = %v, want it to mention %s", name, err, tc.want)
		}
	}
}
