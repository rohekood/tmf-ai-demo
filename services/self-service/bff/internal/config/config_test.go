package config

import (
	"fmt"
	"io/fs"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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

const chartsRoot = "../../../../../releases/charts"

var (
	issuerEnvDecl = regexp.MustCompile(`name:\s*AUTH_ISSUER_URL\b`)
	// issuerEnvWired accepts two shapes: the with form ({{- with .Values.env.authIssuerUrl }} ...
	// value: {{ . | quote }}) and the required form (value: {{ required "msg" .Values.env.authIssuerUrl
	// | quote }}). Anything else, a literal or another value key, is not wired.
	issuerEnvWired = regexp.MustCompile(`\{\{-?\s*with\s+\.Values\.env\.authIssuerUrl\s*-?\}\}\s*-\s*name:\s*AUTH_ISSUER_URL\s*value:\s*\{\{\s*\.\s*\|\s*quote\s*\}\}` +
		`|-\s*name:\s*AUTH_ISSUER_URL\s*value:\s*\{\{-?\s*required\s+"[^"]*"\s+\.Values\.env\.authIssuerUrl\s*\|\s*quote\s*-?\}\}`)
	// issuerValuesKey matches the key anywhere on a line (block or flow style, optionally quoted)
	// and captures its scalar value: quoted, or bare up to a flow separator, comment or space.
	issuerValuesKey = regexp.MustCompile(`["']?authIssuerUrl["']?\s*:\s*("[^"]*"|'[^']*'|[^,}#\s]*)`)
	// issuerDynamicName matches an env name built from a template action (AUTH_ISSUER_{{ ... }}).
	issuerDynamicName = regexp.MustCompile(`AUTH_ISS\w*\{\{`)
	bannedChartWords  = []string{"AUTH_ISSUER_MODE", "devissuer", "token-issuer"}
)

// issuerDefaultProblem reports why a chart default for authIssuerUrl is unacceptable: it must be
// empty or an https URL whose host is not a local/dev issuer.
func issuerDefaultProblem(v string) string {
	if v == "" {
		return ""
	}
	u, err := url.Parse(v)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return fmt.Sprintf("default %q must be empty or an https URL", v)
	}
	h := strings.ToLower(u.Hostname())
	if h == "localhost" || strings.HasSuffix(h, ".localhost") || net.ParseIP(h) != nil && net.ParseIP(h).IsLoopback() ||
		strings.Contains(h, "devissuer") || strings.Contains(h, "token-issuer") {
		return fmt.Sprintf("default %q names a local dev issuer", v)
	}
	return ""
}

// checkChartIssuerGuard scans every chart under root and returns each violation of the rule that
// a chart never points at the BFF's local dev issuer: no AUTH_ISSUER_MODE, devissuer or
// token-issuer anywhere; AUTH_ISSUER_URL only wired from .Values.env.authIssuerUrl (never a
// literal); and every authIssuerUrl default empty or https, never localhost. The second return is
// the number of files scanned.
func checkChartIssuerGuard(root string) ([]string, int) {
	var problems []string
	scanned := 0
	wired := map[string]int{}    // chart -> AUTH_ISSUER_URL env entries wired correctly
	declared := map[string]int{} // chart -> AUTH_ISSUER_URL env entries
	defaults := map[string]int{} // chart -> authIssuerUrl defaults seen in values files
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		scanned++
		text := string(data)
		rel, _ := filepath.Rel(root, path)
		chart := strings.SplitN(filepath.ToSlash(rel), "/", 2)[0]
		for _, banned := range bannedChartWords {
			if strings.Contains(text, banned) {
				problems = append(problems, fmt.Sprintf("%s mentions %q: the local dev issuer must never be configured in a chart", rel, banned))
			}
		}
		inTemplates := strings.Contains(filepath.ToSlash(rel), "/templates/")
		if issuerDynamicName.MatchString(text) {
			problems = append(problems, fmt.Sprintf("%s builds an AUTH_ISS* env name from a template: use the literal AUTH_ISSUER_URL so the guard can check it", rel))
		}
		if inTemplates {
			declared[chart] += len(issuerEnvDecl.FindAllString(text, -1))
			wired[chart] += len(issuerEnvWired.FindAllString(text, -1))
		}
		// Every non-template YAML file (values.yaml, ci/overrides.yaml, ...) can override the default;
		// prose files (README.md, NOTES.txt) only mention it and are not parsed.
		if ext := strings.ToLower(filepath.Ext(path)); !inTemplates && (ext == ".yaml" || ext == ".yml") {
			isValues := strings.HasPrefix(filepath.Base(path), "values")
			for _, m := range issuerValuesKey.FindAllStringSubmatch(text, -1) {
				if isValues {
					defaults[chart]++
				}
				if msg := issuerDefaultProblem(strings.Trim(m[1], `"'`)); msg != "" {
					problems = append(problems, fmt.Sprintf("%s: authIssuerUrl %s", rel, msg))
				}
			}
		}
		return nil
	})
	if err != nil {
		problems = append(problems, err.Error())
	}
	for chart, n := range declared {
		if n == 0 {
			continue
		}
		if wired[chart] != n {
			problems = append(problems, fmt.Sprintf("%s: AUTH_ISSUER_URL must only be set from .Values.env.authIssuerUrl, never a literal", chart))
		}
		if defaults[chart] == 0 {
			problems = append(problems, fmt.Sprintf("%s: sets AUTH_ISSUER_URL but values.yaml has no authIssuerUrl default to check", chart))
		}
	}
	sort.Strings(problems)
	return problems, scanned
}

// The Helm charts must never configure the local issuer: Auth0 (or another real https issuer)
// stays the only issuer outside local development. Service charts may set AUTH_ISSUER_URL for
// their real issuer; the rule is structural, so new charts are covered without an allowlist.
func TestHelmChartsNeverEnableLocalIssuer(t *testing.T) {
	if _, err := os.Stat(chartsRoot); err != nil {
		t.Fatalf("charts dir not found: %v", err)
	}
	problems, scanned := checkChartIssuerGuard(chartsRoot)
	for _, p := range problems {
		t.Error(p)
	}
	if scanned == 0 {
		t.Fatal("no chart files scanned")
	}
}

func TestIssuerDefaultProblem(t *testing.T) {
	for _, ok := range []string{"", "https://tenant.eu.auth0.com/"} {
		if msg := issuerDefaultProblem(ok); msg != "" {
			t.Errorf("%q rejected: %s", ok, msg)
		}
	}
	for _, bad := range []string{"http://token-issuer:9000/", "http://example.com/", "::bad", "https://", "https://localhost/", "https://app.localhost/", "https://127.0.0.1/", "https://devissuer.svc/", "https://token-issuer/"} {
		if issuerDefaultProblem(bad) == "" {
			t.Errorf("%q accepted", bad)
		}
	}
}

func writeChartFixture(t *testing.T, files map[string]string) string {
	t.Helper()
	root := t.TempDir()
	for name, content := range files {
		p := filepath.Join(root, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

const requiredDeployment = "- name: AUTH_ISSUER_URL\n  value: {{ required \"env.authIssuerUrl is required\" .Values.env.authIssuerUrl | quote }}\n"

const goodDeployment = "{{- with .Values.env.authIssuerUrl }}\n- name: AUTH_ISSUER_URL\n  value: {{ . | quote }}\n{{- end }}\n"

func TestChartIssuerGuardFixtures(t *testing.T) {
	cases := []struct {
		name  string
		files map[string]string
		want  string // substring of a violation; empty = clean
	}{
		{"empty default", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/templates/deployment.yaml": goodDeployment}, ""},
		{"https default", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"https://t.auth0.com/\" # real\n", "a/templates/deployment.yaml": goodDeployment}, ""},
		{"http dev issuer default", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"http://token-issuer:9000/\"\n", "a/templates/deployment.yaml": goodDeployment}, "must be empty or an https URL"},
		{"https localhost default", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: https://localhost/\n", "a/templates/deployment.yaml": goodDeployment}, "local dev issuer"},
		{"literal env value", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/templates/deployment.yaml": "- name: AUTH_ISSUER_URL\n  value: \"https://x/\"\n"}, "never a literal"},
		{"required form", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/templates/deployment.yaml": requiredDeployment}, ""},
		{"required form on another key", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/templates/deployment.yaml": "- name: AUTH_ISSUER_URL\n  value: {{ required \"x\" .Values.env.other | quote }}\n"}, "never a literal"},
		{"required form with literal fallback", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/templates/deployment.yaml": "- name: AUTH_ISSUER_URL\n  value: {{ required \"x\" \"https://x/\" | quote }}\n"}, "never a literal"},
		{"flow style http default", map[string]string{"a/values.yaml": "env: {authIssuerUrl: \"http://localhost:9000/\"}\n", "a/templates/deployment.yaml": goodDeployment}, "must be empty or an https URL"},
		{"flow style bare http default", map[string]string{"a/values.yaml": "env: { authIssuerUrl: http://x/, other: 1 }\n", "a/templates/deployment.yaml": goodDeployment}, "must be empty or an https URL"},
		{"flow style single-quoted key and value", map[string]string{"a/values.yaml": "env: {'authIssuerUrl': 'http://x/'}\n", "a/templates/deployment.yaml": goodDeployment}, "must be empty or an https URL"},
		{"flow style https default", map[string]string{"a/values.yaml": "env: {authIssuerUrl: \"https://t.auth0.com/\"}\n", "a/templates/deployment.yaml": goodDeployment}, ""},
		{"http default in non-values file", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/ci/overrides.yaml": "env:\n  authIssuerUrl: http://example.com/\n", "a/templates/deployment.yaml": goodDeployment}, "a/ci/overrides.yaml: authIssuerUrl"},
		{"https override in non-values file", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/ci/overrides.yml": "env:\n  authIssuerUrl: https://t.auth0.com/\n", "a/templates/deployment.yaml": goodDeployment}, ""},
		{"bare value before closing brace passes", map[string]string{"a/values.yaml": "env: {authIssuerUrl: https://t.auth0.com/}\n", "a/templates/deployment.yaml": goodDeployment}, ""},
		{"bare host-only value before closing brace passes", map[string]string{"a/values.yaml": "env: {authIssuerUrl: https://t.auth0.com}\n", "a/templates/deployment.yaml": goodDeployment}, ""},
		{"bare value before closing brace fails", map[string]string{"a/values.yaml": "env: {authIssuerUrl: http://x/}\n", "a/templates/deployment.yaml": goodDeployment}, "must be empty or an https URL"},
		{"readme mention ignored", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/README.md": "Set authIssuerUrl: http://x/ for dev\n", "a/templates/NOTES.txt": "authIssuerUrl: http://x/\n", "a/templates/deployment.yaml": goodDeployment}, ""},
		{"non-values yml still scanned", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/ci/o.YML": "authIssuerUrl: http://x/\n", "a/templates/deployment.yaml": goodDeployment}, "a/ci/o.YML: authIssuerUrl"},
		{"dynamic env name", map[string]string{"a/values.yaml": "env:\n  authIssuerUrl: \"\"\n", "a/templates/deployment.yaml": goodDeployment + "- name: AUTH_ISSUER_{{ \"MODE\" }}\n  value: local\n"}, "builds an AUTH_ISS* env name"},
		{"dynamic env name other suffix", map[string]string{"a/templates/deployment.yaml": "- name: AUTH_ISS{{ .Values.x }}\n"}, "builds an AUTH_ISS* env name"},
		{"no default to check", map[string]string{"a/values.yaml": "env: {}\n", "a/templates/deployment.yaml": goodDeployment}, "no authIssuerUrl default"},
		{"issuer mode", map[string]string{"a/templates/deployment.yaml": "- name: AUTH_ISSUER_MODE\n  value: local\n"}, "AUTH_ISSUER_MODE"},
		{"devissuer", map[string]string{"a/values.yaml": "# see devissuer\n"}, "devissuer"},
		{"no issuer at all", map[string]string{"a/values.yaml": "replicas: 1\n"}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			problems, scanned := checkChartIssuerGuard(writeChartFixture(t, c.files))
			if scanned != len(c.files) {
				t.Fatalf("scanned %d files, want %d", scanned, len(c.files))
			}
			if c.want == "" {
				if len(problems) != 0 {
					t.Fatalf("unexpected violations: %v", problems)
				}
				return
			}
			if !strings.Contains(strings.Join(problems, "\n"), c.want) {
				t.Fatalf("violations %v do not contain %q", problems, c.want)
			}
		})
	}
}

func TestChartIssuerGuardWalkError(t *testing.T) {
	problems, _ := checkChartIssuerGuard(filepath.Join(t.TempDir(), "missing"))
	if len(problems) == 0 {
		t.Fatal("a missing root must be reported")
	}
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

func TestLoad_RecommendationURL(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", ""}, // off by default
		{"http://recommendation:8080/", "http://recommendation:8080"},
	} {
		t.Setenv("RECOMMENDATION_URL", tc.env)
		if got := Load().RecommendationURL; got != tc.want {
			t.Errorf("RECOMMENDATION_URL %q: got %q, want %q", tc.env, got, tc.want)
		}
	}
}

func TestLoad_CustomerEngagement(t *testing.T) {
	for _, tc := range []struct{ env, want string }{
		{"", ""}, // off by default
		{"http://customer-engagement:8080/", "http://customer-engagement:8080"},
	} {
		t.Setenv("CUSTOMER_ENGAGEMENT_URL", tc.env)
		if got := Load().CustomerEngagementURL; got != tc.want {
			t.Errorf("CUSTOMER_ENGAGEMENT_URL %q: got %q, want %q", tc.env, got, tc.want)
		}
	}
	t.Setenv("CUSTOMER_ENGAGEMENT_CLIENT_ID", "bff")
	t.Setenv("CUSTOMER_ENGAGEMENT_CLIENT_SECRET", "s")
	if cfg := Load(); cfg.CustomerEngagementClientID != "bff" || cfg.CustomerEngagementClientSecret != "s" {
		t.Errorf("credential = %q/%q", cfg.CustomerEngagementClientID, cfg.CustomerEngagementClientSecret)
	}
}

func TestValidate_CustomerEngagementNeedsAClientID(t *testing.T) {
	cfg := &Config{AuthIssuerMode: IssuerModeAuth0, CustomerEngagementURL: "http://ce:8080"}
	if err := cfg.validate(func(string) (string, bool) { return "", false }); err == nil || !strings.Contains(err.Error(), "CUSTOMER_ENGAGEMENT_CLIENT_ID") {
		t.Errorf("err = %v, want it to mention CUSTOMER_ENGAGEMENT_CLIENT_ID", err)
	}
	cfg.CustomerEngagementClientID = "bff"
	if err := cfg.validate(func(string) (string, bool) { return "", false }); err != nil {
		t.Errorf("err = %v", err)
	}
}
