package main

import (
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"tmf/services/account-payment/internal/adapter/gateway"
	"tmf/services/account-payment/internal/core/ports"
	"tmf/services/account-payment/internal/usecase"
)

// gatewayMock is the GATEWAY_PROVIDER value of the in-process mock (internal/adapter/gateway).
const gatewayMock = "mock"

// newGateway chooses the payment gateway adapter, so a bad choice stops the start before anything
// is opened. GATEWAY_PROVIDER names the adapter; unset it is "mock", the in-process test double
// (for tests and staging). It is the only adapter until a real provider's is written
// (docs/interfaces/external/payment-gateway.md), so any other value is refused. A production
// deployment must not run the mock without anyone noticing: with APP_ENV=production (or "prod",
// as the self-service BFF also reads it) the start is refused unless GATEWAY_ALLOW_MOCK=true says
// it is intended (a pilot that moves no real money), and then a warning is logged.
func newGateway(getEnv func(string) string) (ports.Gateway, error) {
	provider := strings.ToLower(strings.TrimSpace(getEnv("GATEWAY_PROVIDER")))
	if provider == "" {
		provider = gatewayMock
	}
	if provider != gatewayMock {
		return nil, fmt.Errorf("GATEWAY_PROVIDER %q is unknown: the only provider is %q", provider, gatewayMock)
	}
	if isProduction(getEnv("APP_ENV")) {
		allowed := false
		if v := getEnv("GATEWAY_ALLOW_MOCK"); v != "" {
			b, err := strconv.ParseBool(v)
			if err != nil {
				return nil, fmt.Errorf("GATEWAY_ALLOW_MOCK must be true or false, got %q", v)
			}
			allowed = b
		}
		if !allowed {
			return nil, fmt.Errorf("GATEWAY_PROVIDER %q is the mock payment gateway, a test double: refused with APP_ENV=production "+
				"(configure a real provider, or set GATEWAY_ALLOW_MOCK=true to run it knowingly)", provider)
		}
		slog.Warn("running the mock payment gateway in production: no money is moved", "provider", provider)
	}
	return gateway.NewMock(), nil
}

// isProduction mirrors the self-service BFF's reading of APP_ENV (services/self-service/bff/internal/config):
// "production" and "prod", case-insensitive. Each service is a module of its own and no shared
// package holds the notion, so it is repeated here (as geo-address does) rather than a module
// dependency added.
func isProduction(env string) bool {
	switch strings.ToLower(strings.TrimSpace(env)) {
	case "production", "prod":
		return true
	}
	return false
}

// gatewayTimeout is GATEWAY_TIMEOUT: the deadline of each call to the payment gateway (a Go
// duration such as "10s"; unset it is usecase.DefaultGatewayTimeout). Each call runs inside the
// payment lock's transaction, so it must stay well below the consumers' 30-second message timeout.
func gatewayTimeout(getEnv func(string) string) (time.Duration, error) {
	v := strings.TrimSpace(getEnv("GATEWAY_TIMEOUT"))
	if v == "" {
		return usecase.DefaultGatewayTimeout, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 || d >= messageTimeout {
		return 0, fmt.Errorf("GATEWAY_TIMEOUT must be a duration above 0 and below %s (the message timeout), got %q", messageTimeout, v)
	}
	return d, nil
}
