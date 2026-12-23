package config

import (
	"os"

	"tmf/pkg/httpport"
)

type Config struct {
	RabbitMQURL string
	PostgresURL string
	HTTPPort    string
	// AutoDeclareTopology controls whether the service creates its RabbitMQ
	// exchanges/queues on startup. Enabled for local/dev (RABBITMQ_AUTO_DECLARE=true);
	// disabled in production, where the topology is provisioned out-of-band
	// (e.g. RabbitMQ Operator CRDs) and services must only bind/consume.
	AutoDeclareTopology bool
}

// Load reads the configuration from the environment. HTTP_PORT is 8080 when unset or empty (an
// empty value means "use the default", as in every service) and otherwise must be an integer in 1-65535:
// 0 would let the kernel pick a port nothing can probe, and a non-numeric value only fails at
// bind time. Tests that need a kernel-assigned port rewrite the address where the server binds.
func Load() (*Config, error) {
	port, err := httpport.Resolve(getEnv("HTTP_PORT", "8080"), "8080")
	if err != nil {
		return nil, err
	}
	return &Config{
		RabbitMQURL:         getEnv("RABBITMQ_URL", "amqp://guest:guest@localhost:5672/"),
		PostgresURL:         getEnv("POSTGRES_URL", "postgres://postgres:password@localhost:5432/tmf_party_db?sslmode=disable"),
		HTTPPort:            port,
		AutoDeclareTopology: getEnv("RABBITMQ_AUTO_DECLARE", "false") == "true",
	}, nil
}

func getEnv(key, fallback string) string {
	if value, ok := os.LookupEnv(key); ok {
		return value
	}
	return fallback
}
