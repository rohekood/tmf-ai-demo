package ratelimit

import (
	"bytes"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
)

func env(m map[string]string) func(string) (string, bool) {
	return func(k string) (string, bool) { v, ok := m[k]; return v, ok }
}

func TestParseEnvDefaults(t *testing.T) {
	cfg, err := ParseEnv(env(nil))
	if err != nil {
		t.Fatal(err)
	}
	d := Defaults()
	if !cfg.Enabled || cfg.User != d.User || cfg.IP != d.IP || cfg.PreAuth != d.PreAuth || cfg.WSConnect != d.WSConnect ||
		cfg.WSMessage != d.WSMessage || cfg.MaxKeys != d.MaxKeys || len(cfg.TrustedProxies) != 0 {
		t.Fatalf("cfg = %+v, want defaults %+v", cfg, d)
	}
}

func TestParseEnvEmptyMeansDefault(t *testing.T) {
	cfg, err := ParseEnv(env(map[string]string{"RATE_LIMIT_ENABLED": "", "RATE_LIMIT_USER_RPS": " ", "RATE_LIMIT_TRUSTED_PROXIES": ""}))
	if err != nil || !cfg.Enabled || cfg.User != Defaults().User {
		t.Fatalf("cfg=%+v err=%v", cfg, err)
	}
}

func TestParseEnvOverrides(t *testing.T) {
	cfg, err := ParseEnv(env(map[string]string{
		"RATE_LIMIT_ENABLED":          "false",
		"RATE_LIMIT_USER_RPS":         "2.5",
		"RATE_LIMIT_USER_BURST":       "7",
		"RATE_LIMIT_IP_RPS":           "1",
		"RATE_LIMIT_IP_BURST":         "2",
		"RATE_LIMIT_PREAUTH_RPS":      "8",
		"RATE_LIMIT_PREAUTH_BURST":    "9",
		"RATE_LIMIT_WS_CONNECT_RPS":   "3",
		"RATE_LIMIT_WS_CONNECT_BURST": "4",
		"RATE_LIMIT_WS_MESSAGE_RPS":   "5",
		"RATE_LIMIT_WS_MESSAGE_BURST": "6",
		"RATE_LIMIT_MAX_KEYS":         "99",
		"RATE_LIMIT_TRUSTED_PROXIES":  "10.0.0.0/8, 192.168.0.1 ,, 2001:db8::/32",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Enabled || cfg.User != (Limit{2.5, 7}) || cfg.IP != (Limit{1, 2}) || cfg.PreAuth != (Limit{8, 9}) || cfg.WSConnect != (Limit{3, 4}) ||
		cfg.WSMessage != (Limit{5, 6}) || cfg.MaxKeys != 99 || len(cfg.TrustedProxies) != 3 {
		t.Fatalf("cfg = %+v", cfg)
	}
	if got := cfg.TrustedProxies[1].String(); got != "192.168.0.1/32" {
		t.Fatalf("single address prefix = %s", got)
	}
}

func TestParseEnvRejectsBadValues(t *testing.T) {
	bad := map[string]string{
		"RATE_LIMIT_ENABLED":         "maybe",
		"RATE_LIMIT_USER_RPS":        "0",
		"RATE_LIMIT_IP_RPS":          "fast",
		"RATE_LIMIT_PREAUTH_BURST":   "0",
		"RATE_LIMIT_WS_CONNECT_RPS":  "-1",
		"RATE_LIMIT_WS_MESSAGE_RPS":  "NaN",
		"RATE_LIMIT_USER_BURST":      "0",
		"RATE_LIMIT_IP_BURST":        "1.5",
		"RATE_LIMIT_MAX_KEYS":        "0",
		"RATE_LIMIT_TRUSTED_PROXIES": "10.0.0.0/8,nonsense",
	}
	_, err := ParseEnv(env(bad))
	if err == nil {
		t.Fatal("bad values accepted")
	}
	for k := range bad {
		if !strings.Contains(err.Error(), k) {
			t.Errorf("error does not name %s: %v", k, err)
		}
	}
	if _, err := ParseEnv(env(map[string]string{"RATE_LIMIT_MAX_KEYS": "x"})); err == nil {
		t.Fatal("non-numeric max keys accepted")
	}
}

func TestParseEnvAcceptsTheMinimums(t *testing.T) {
	cfg, err := ParseEnv(env(map[string]string{
		"RATE_LIMIT_USER_BURST": "1", "RATE_LIMIT_WS_CONNECT_BURST": "1", "RATE_LIMIT_MAX_KEYS": "1",
	}))
	if err != nil || cfg.User.Burst != 1 || cfg.WSConnect.Burst != 1 || cfg.MaxKeys != 1 {
		t.Fatalf("cfg=%+v err=%v: a burst and a key bound of 1 are valid", cfg, err)
	}
}

func TestLogTrustedProxies(t *testing.T) {
	run := func(c Config) string {
		var buf bytes.Buffer
		c.LogTrustedProxies(slog.New(slog.NewTextHandler(&buf, nil)))
		return buf.String()
	}
	if out := run(Config{Enabled: false}); out != "" {
		t.Errorf("disabled logged: %q", out)
	}
	if out := run(Config{Enabled: true}); !strings.Contains(out, "level=WARN") || !strings.Contains(out, "RATE_LIMIT_TRUSTED_PROXIES is empty") {
		t.Errorf("empty list: %q", out)
	}
	c := Config{Enabled: true, TrustedProxies: []netip.Prefix{netip.MustParsePrefix("10.0.0.0/8"), netip.MustParsePrefix("192.168.0.1/32")}}
	out := run(c)
	if !strings.Contains(out, "level=INFO") || !strings.Contains(out, "10.0.0.0/8") || !strings.Contains(out, "192.168.0.1/32") {
		t.Errorf("configured list: %q", out)
	}
}
