package accounts_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/adapter/accounts"
	"tmf/services/rating/internal/core/domain"
)

func client(t *testing.T, h http.HandlerFunc) *accounts.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := accounts.New(srv.URL+"/", srv.Client())
	require.NoError(t, err)
	return c
}

func TestAccountOf_AsksForTheAccountOfTheRelatedParty(t *testing.T) {
	var gotPath, gotCustomer, gotMethod string
	c := client(t, func(w http.ResponseWriter, r *http.Request) {
		gotPath, gotCustomer, gotMethod = r.URL.Path, r.URL.Query().Get("relatedParty.id"), r.Method
		_, _ = w.Write([]byte(`[{"id":"acc-1","name":"x"}]`))
	})
	id, err := c.AccountOf(context.Background(), "cust 1")
	require.NoError(t, err)
	assert.Equal(t, "acc-1", id)
	assert.Equal(t, http.MethodGet, gotMethod)
	assert.Equal(t, accounts.Path, gotPath)
	assert.Equal(t, "cust 1", gotCustomer)
}

func TestAccountOf_ACustomerWithoutAnAccount(t *testing.T) {
	c := client(t, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[]`)) })
	_, err := c.AccountOf(context.Background(), "cust-1")
	assert.ErrorIs(t, err, domain.ErrNoAccount)
}

func TestAccountOf_EveryOtherFailureIsUnavailable(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"500":        func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusInternalServerError) },
		"not json":   func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{`)) },
		"not a list": func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"id":"a"}`)) },
		"no id":      func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`[{}]`)) },
	} {
		_, err := client(t, h).AccountOf(context.Background(), "cust-1")
		assert.ErrorIs(t, err, domain.ErrAccountUnavailable, name)
	}

	srv := httptest.NewServer(http.NotFoundHandler())
	c, err := accounts.New(srv.URL, nil)
	require.NoError(t, err)
	srv.Close()
	_, err = c.AccountOf(context.Background(), "cust-1")
	assert.ErrorIs(t, err, domain.ErrAccountUnavailable, "unreachable")

	_, err = c.AccountOf(nil, "cust-1") //nolint:staticcheck // a nil context is the way to a request that cannot be built
	assert.ErrorIs(t, err, domain.ErrAccountUnavailable, "no request")
}

func TestNew_RefusesAnUnusableURL(t *testing.T) {
	for _, u := range []string{"", "ftp://x", "http://", "://bad", "host:80"} {
		_, err := accounts.New(u, nil)
		assert.Error(t, err, u)
	}
}
