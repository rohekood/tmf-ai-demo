package config

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestLoadConfig(t *testing.T) {
	os.Clearenv()

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RabbitMQURL != "amqp://guest:guest@localhost:5672/" {
		t.Errorf("Expected default RabbitMQURL, got %s", cfg.RabbitMQURL)
	}
	if cfg.PostgresURL != "postgres://postgres:password@localhost:5432/tmf_party_db?sslmode=disable" {
		t.Errorf("Expected default PostgresURL, got %s", cfg.PostgresURL)
	}
	if cfg.HTTPPort != "8080" {
		t.Errorf("Expected default HTTPPort, got %s", cfg.HTTPPort)
	}

	t.Setenv("RABBITMQ_URL", "amqp://test")
	t.Setenv("POSTGRES_URL", "postgres://test")
	t.Setenv("HTTP_PORT", "9090")

	cfg, err = Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RabbitMQURL != "amqp://test" {
		t.Errorf("Expected amqp://test, got %s", cfg.RabbitMQURL)
	}
	if cfg.PostgresURL != "postgres://test" {
		t.Errorf("Expected postgres://test, got %s", cfg.PostgresURL)
	}
	if cfg.HTTPPort != "9090" {
		t.Errorf("Expected 9090, got %s", cfg.HTTPPort)
	}
}

func TestLoadConfig_RejectsInvalidHTTPPort(t *testing.T) {
	for _, bad := range []string{"0", "-1", "65536", "99999", "http", "80.5", " 80"} {
		t.Setenv("HTTP_PORT", bad)
		cfg, err := Load()
		if err == nil || cfg != nil {
			t.Errorf("HTTP_PORT=%q: expected an error, got %v", bad, cfg)
		}
	}
}

func TestLoadConfig_AcceptsPortBounds(t *testing.T) {
	for _, ok := range []string{"1", "65535"} {
		t.Setenv("HTTP_PORT", ok)
		cfg, err := Load()
		if err != nil || cfg.HTTPPort != ok {
			t.Errorf("HTTP_PORT=%q: got %v, %v", ok, cfg, err)
		}
	}
}

// A set-but-empty HTTP_PORT means "use the default" in every service (a chart may template an
// empty value); it is not a startup error and not an ephemeral port.
func TestLoadConfig_EmptyHTTPPortUsesTheDefault(t *testing.T) {
	t.Setenv("HTTP_PORT", "")
	cfg, err := Load()
	if err != nil || cfg.HTTPPort != "8080" {
		t.Fatalf("HTTP_PORT empty: got %v, %v; want 8080", cfg, err)
	}
}

func TestLoadConfig_OutboxRetention(t *testing.T) {
	os.Clearenv()
	cfg, err := Load()
	if err != nil || cfg.OutboxRetention != DefaultOutboxRetention || DefaultOutboxRetention != 168*time.Hour {
		t.Fatalf("unset: got %v, %v; want the 168h default", cfg, err)
	}

	t.Setenv("PARTY_MANAGEMENT_OUTBOX_RETENTION", "36h")
	cfg, err = Load()
	if err != nil || cfg.OutboxRetention != 36*time.Hour {
		t.Fatalf("36h: got %v, %v", cfg, err)
	}
}

func TestLoadConfig_RejectsInvalidOutboxRetention(t *testing.T) {
	for _, bad := range []string{"soon", "0s", "-1h", "7"} {
		t.Setenv("PARTY_MANAGEMENT_OUTBOX_RETENTION", bad)
		cfg, err := Load()
		if err == nil || cfg != nil {
			t.Errorf("retention %q: expected an error, got %v", bad, cfg)
		} else if !strings.Contains(err.Error(), "PARTY_MANAGEMENT_OUTBOX_RETENTION") {
			t.Errorf("retention %q: the error must name the variable, got %v", bad, err)
		}
	}
}

func TestLoadConfig_AttachmentStoreMockIsAllowedInDevelopmentOnly(t *testing.T) {
	for _, tc := range []struct {
		name, appEnv, allow string
		want                bool
	}{
		{"unset means production", "", "", false},
		{"prod", "prod", "", false},
		{"production", "production", "", false},
		{"Production padded", " Production ", "", false},
		{"staging", "staging", "", false},
		{"dev", "dev", "", true},
		{"development mixed case", "Development", "", true},
		{"test", "test", "", true},
		{"unset with opt-in", "", "true", true},
		{"production with opt-in", "production", "true", true},
		{"staging with opt-in", "staging", "true", true},
		{"production with another value", "production", "yes", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			os.Clearenv()
			t.Setenv("APP_ENV", tc.appEnv)
			t.Setenv("PARTY_MANAGEMENT_ATTACHMENT_STORE_ALLOW_MOCK", tc.allow)
			cfg, err := Load()
			if err != nil {
				t.Fatal(err)
			}
			if cfg.AttachmentStoreAllowMock != tc.want {
				t.Errorf("AttachmentStoreAllowMock = %v, want %v", cfg.AttachmentStoreAllowMock, tc.want)
			}
		})
	}
}

// TestLoadConfig_AttachmentStoreMockDefaultsOffWhenAppEnvIsTrulyUnset leaves APP_ENV and the
// opt-in variable absent from the environment (not set to an empty string), so it exercises the
// getEnv("APP_ENV", "") default: an unset APP_ENV must mean production.
func TestLoadConfig_AttachmentStoreMockDefaultsOffWhenAppEnvIsTrulyUnset(t *testing.T) {
	os.Clearenv()
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := os.LookupEnv("APP_ENV"); ok {
		t.Fatal("APP_ENV must be unset for this test")
	}
	if _, ok := os.LookupEnv("PARTY_MANAGEMENT_ATTACHMENT_STORE_ALLOW_MOCK"); ok {
		t.Fatal("PARTY_MANAGEMENT_ATTACHMENT_STORE_ALLOW_MOCK must be unset for this test")
	}
	if cfg.AttachmentStoreAllowMock {
		t.Error("AttachmentStoreAllowMock = true with APP_ENV unset, want false (unset means production)")
	}
}
