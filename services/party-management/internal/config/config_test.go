package config

import (
	"os"
	"testing"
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
