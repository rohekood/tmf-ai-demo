package configurator_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/adapter/configurator"
	"tmf/services/shopping-cart/internal/core/ports"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var lines = []ports.ConfigurationLine{{OfferingID: "o1", Quantity: 1}, {OfferingID: "o2", Quantity: 3}}

func serve(t *testing.T, h http.HandlerFunc) *configurator.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return configurator.NewClient(srv.URL+"/", time.Second)
}

func TestCheck_ValidSendsTheLinesAndAccepts(t *testing.T) {
	var got struct {
		ConfigurationItem []struct {
			ProductOffering struct{ ID string } `json:"productOffering"`
			Quantity        int
		} `json:"configurationItem"`
	}
	c := serve(t, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, http.MethodPost, r.Method)
		assert.Equal(t, "/tmf-api/productConfigurationManagement/v4/checkProductConfiguration", r.URL.Path)
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&got))
		_, _ = w.Write([]byte(`{"@type":"CheckProductConfiguration","state":"valid"}`))
	})

	require.NoError(t, c.Check(context.Background(), lines))

	require.Len(t, got.ConfigurationItem, 2)
	assert.Equal(t, "o2", got.ConfigurationItem[1].ProductOffering.ID)
	assert.Equal(t, 3, got.ConfigurationItem[1].Quantity)
}

func TestCheck_InvalidCarriesTheViolations(t *testing.T) {
	c := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"state":"invalid","violation":[{"code":"INCOMPATIBLE_OFFERINGS","message":"A excludes B."},{"code":"DEPENDENCY_MISSING","message":"C needs D."}]}`))
	})

	err := c.Check(context.Background(), lines)

	require.ErrorIs(t, err, ports.ErrConfigurationInvalid)
	assert.NotErrorIs(t, err, ports.ErrConfiguratorUnavailable)
	var invalid *ports.ConfigurationInvalidError
	require.ErrorAs(t, err, &invalid)
	assert.Equal(t, []ports.ConfigurationViolation{
		{Code: "INCOMPATIBLE_OFFERINGS", Message: "A excludes B."}, {Code: "DEPENDENCY_MISSING", Message: "C needs D."}}, invalid.Violations)
}

// Everything that is not a verdict fails closed.
func TestCheck_NoVerdictFailsClosed(t *testing.T) {
	status := func(code int) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(code) }
	}
	cases := map[string]struct {
		h         http.HandlerFunc
		permanent bool
	}{
		"502 (the catalog did not answer)": {status(http.StatusBadGateway), false},
		"500":                              {status(http.StatusInternalServerError), false},
		"400 (rejected request)":           {status(http.StatusBadRequest), true},
		"unexpected 3xx/2xx other than 200": {func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusNoContent)
		}, false},
		"not json": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("<html>")) }, false},
		"unknown state": {func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"state":"maybe"}`))
		}, false},
		"empty object": {func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }, false},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			err := serve(t, tc.h).Check(context.Background(), lines)

			require.ErrorIs(t, err, ports.ErrConfiguratorUnavailable)
			assert.NotErrorIs(t, err, ports.ErrConfigurationInvalid)
			assert.Equal(t, tc.permanent, rabbitmq.IsPermanent(err))
		})
	}
}

func TestCheck_TimeoutFailsClosed(t *testing.T) {
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(func() { close(release); srv.Close() })
	c := configurator.NewClient(srv.URL, 50*time.Millisecond)

	start := time.Now()
	err := c.Check(context.Background(), lines)

	require.ErrorIs(t, err, ports.ErrConfiguratorUnavailable)
	assert.False(t, rabbitmq.IsPermanent(err))
	assert.Less(t, time.Since(start), 2*time.Second)
}

func TestCheck_UnreachableFailsClosed(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close() // nothing listens any more

	err := configurator.NewClient(url, time.Second).Check(context.Background(), lines)

	require.ErrorIs(t, err, ports.ErrConfiguratorUnavailable)
	assert.False(t, rabbitmq.IsPermanent(err))
}

func TestCheck_UnbuildableRequestFailsClosed(t *testing.T) {
	err := configurator.NewClient("http://bad host", time.Second).Check(context.Background(), lines)

	require.ErrorIs(t, err, ports.ErrConfiguratorUnavailable)
}
