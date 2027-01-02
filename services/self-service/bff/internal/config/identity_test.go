package config

import (
	"strings"
	"testing"
)

func TestLoad_Identity(t *testing.T) {
	for _, k := range []string{"IDENTITY_PROVIDER", "IDENTITY_PROVIDER_ALLOW_MOCK", "AUTH0_MGMT_CLIENT_ID", "AUTH0_MGMT_CLIENT_SECRET", "IDENTITY_ERASURE_QUEUE"} {
		t.Setenv(k, "")
	}
	if c := Load().Identity; c.Enabled() || c.Provider != "" || c.ErasureQueue != "" {
		t.Errorf("default = %+v, want off", c)
	}
	t.Setenv("IDENTITY_PROVIDER", " Auth0 ")
	t.Setenv("IDENTITY_PROVIDER_ALLOW_MOCK", "true")
	t.Setenv("AUTH0_MGMT_CLIENT_ID", "id")
	t.Setenv("AUTH0_MGMT_CLIENT_SECRET", "secret")
	t.Setenv("IDENTITY_ERASURE_QUEUE", " q.bff.customer.erasure ")
	c := Load().Identity
	if !c.Enabled() || c.Provider != IdentityProviderAuth0 || !c.AllowMock || c.ClientID != "id" || c.ClientSecret != "secret" || c.ErasureQueue != "q.bff.customer.erasure" {
		t.Errorf("loaded = %+v", c)
	}
}

func TestIdentityValidate(t *testing.T) {
	tests := []struct {
		name string
		c    IdentityConfig
		env  map[string]string
		want string // substring of the error; "" = valid
	}{
		{"off by default", IdentityConfig{}, nil, ""},
		{"off in production too", IdentityConfig{}, map[string]string{"APP_ENV": "production"}, ""},
		{"queue needs a provider", IdentityConfig{ErasureQueue: "q"}, nil, "IDENTITY_ERASURE_QUEUE needs IDENTITY_PROVIDER"},
		{"auth0 ok", IdentityConfig{Provider: "auth0", ClientID: "i", ClientSecret: "s", ErasureQueue: "q"}, nil, ""},
		{"auth0 needs the id", IdentityConfig{Provider: "auth0", ClientSecret: "s"}, nil, "AUTH0_MGMT_CLIENT_ID"},
		{"auth0 needs the secret", IdentityConfig{Provider: "auth0", ClientID: "i"}, nil, "AUTH0_MGMT_CLIENT_SECRET"},
		{"mock in dev", IdentityConfig{Provider: "mock"}, map[string]string{"APP_ENV": " Dev "}, ""},
		{"mock in test", IdentityConfig{Provider: "mock"}, map[string]string{"APP_ENV": "test"}, ""},
		{"mock refused when APP_ENV is unset (production)", IdentityConfig{Provider: "mock"}, nil, "refused"},
		{"mock refused in production", IdentityConfig{Provider: "mock"}, map[string]string{"APP_ENV": "production"}, "refused"},
		{"mock refused in staging", IdentityConfig{Provider: "mock"}, map[string]string{"APP_ENV": "staging"}, "refused"},
		{"mock allowed knowingly", IdentityConfig{Provider: "mock", AllowMock: true}, nil, ""},
		{"unknown provider", IdentityConfig{Provider: "okta"}, nil, "not supported"},
		{"allow flag must be a boolean", IdentityConfig{Provider: "auth0", ClientID: "i", ClientSecret: "s", allowMockRaw: "maybe"}, nil, "not a boolean"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.c.validate(func(k string) (string, bool) { v, ok := tc.env[k]; return v, ok })
			switch {
			case tc.want == "" && err != nil:
				t.Errorf("unexpected error: %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Errorf("error = %v, want it to contain %q", err, tc.want)
			}
		})
	}
}

func TestConfigValidate_RefusesTheMockIdentityInProduction(t *testing.T) {
	cfg := &Config{AuthIssuerMode: IssuerModeAuth0, Identity: IdentityConfig{Provider: IdentityProviderMock}}
	err := cfg.validate(func(string) (string, bool) { return "", false })
	if err == nil || !strings.Contains(err.Error(), "IDENTITY_PROVIDER") {
		t.Errorf("err = %v", err)
	}
}
