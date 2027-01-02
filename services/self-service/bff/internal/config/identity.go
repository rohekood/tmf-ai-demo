package config

import (
	"errors"
	"fmt"
	"strconv"
	"strings"

	"tmf/pkg/erasure"
)

// Identity provider adapters (IDENTITY_PROVIDER).
const (
	// IdentityProviderMock is the in-memory stand-in for tests and the dev stack.
	IdentityProviderMock = "mock"
	// IdentityProviderAuth0 writes app_metadata with the Auth0 Management API.
	IdentityProviderAuth0 = "auth0"
)

// IdentityConfig says how the BFF keeps the identity provider's app_metadata.customer_id in step with
// customer-management (docs/interfaces/external/identity-provider.md 2.2 and 2.3).
type IdentityConfig struct {
	// Provider is IDENTITY_PROVIDER: "" (default) switches the sync off, "auth0" or "mock".
	Provider string
	// AllowMock is IDENTITY_PROVIDER_ALLOW_MOCK: says that running the mock where APP_ENV is not a
	// development value is intended.
	AllowMock    bool
	allowMockRaw string
	// ClientID and ClientSecret are the M2M application of the Management API
	// (AUTH0_MGMT_CLIENT_ID / _SECRET; the secret reaches the pod through gitops/SOPS). Required for
	// "auth0".
	ClientID, ClientSecret string
	// ErasureQueue is IDENTITY_ERASURE_QUEUE: the durable queue on which the BFF consumes
	// evt.customer.deleted to clear the customer id. Unset (default) = the consumer is off, because
	// the broker declares queues passively and the queue must be provisioned first.
	ErasureQueue string
}

func loadIdentity(get func(key, fallback string) string) IdentityConfig {
	c := IdentityConfig{
		Provider:     strings.ToLower(strings.TrimSpace(get("IDENTITY_PROVIDER", ""))),
		allowMockRaw: get("IDENTITY_PROVIDER_ALLOW_MOCK", ""),
		ClientID:     get("AUTH0_MGMT_CLIENT_ID", ""),
		ClientSecret: get("AUTH0_MGMT_CLIENT_SECRET", ""),
		ErasureQueue: strings.TrimSpace(get("IDENTITY_ERASURE_QUEUE", "")),
	}
	c.AllowMock, _ = strconv.ParseBool(c.allowMockRaw) // validate refuses a value that is not a boolean
	return c
}

// Enabled reports whether the customer id is synced to the identity provider at all.
func (c IdentityConfig) Enabled() bool { return c.Provider != "" }

// validate refuses a setting that cannot work, and the mock outside development: an unset APP_ENV is
// production (erasure.IsDevEnvironment), where the mock is refused unless IDENTITY_PROVIDER_ALLOW_MOCK=true.
func (c IdentityConfig) validate(lookup func(string) (string, bool)) error {
	if c.allowMockRaw != "" {
		if _, err := strconv.ParseBool(c.allowMockRaw); err != nil {
			return fmt.Errorf("IDENTITY_PROVIDER_ALLOW_MOCK %q is not a boolean (use true or false)", c.allowMockRaw)
		}
	}
	switch c.Provider {
	case "":
		if c.ErasureQueue != "" {
			return errors.New("IDENTITY_ERASURE_QUEUE needs IDENTITY_PROVIDER: there is nothing to clear without an identity provider")
		}
	case IdentityProviderMock:
		if env, _ := lookup("APP_ENV"); !erasure.IsDevEnvironment(env) && !c.AllowMock {
			return fmt.Errorf("IDENTITY_PROVIDER %q is a test double: refused unless APP_ENV is one of %s (APP_ENV=%q; unset means production); "+
				"configure the real provider, or set IDENTITY_PROVIDER_ALLOW_MOCK=true to run it knowingly",
				c.Provider, strings.Join(erasure.DevEnvironments, ", "), strings.TrimSpace(env))
		}
	case IdentityProviderAuth0:
		if c.ClientID == "" || c.ClientSecret == "" {
			return errors.New("AUTH0_MGMT_CLIENT_ID and AUTH0_MGMT_CLIENT_SECRET are required when IDENTITY_PROVIDER=auth0")
		}
	default:
		return fmt.Errorf("IDENTITY_PROVIDER %q is not supported (use %q or %q, or leave it unset)", c.Provider, IdentityProviderAuth0, IdentityProviderMock)
	}
	return nil
}
