package catalogclient_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/order-decomposition/internal/adapter/catalogclient"
)

const path = "/tmf-api/serviceCatalogManagement/v4/serviceSpecification"

func specJSON(id string) string {
	return fmt.Sprintf(`{"id":%q,"@type":"ResourceFacingServiceSpecification","lifecycleStatus":"Active","lastUpdate":"2026-12-24T10:00:00Z"}`, id)
}

func TestListSpecifications_PagesUntilTheTotalIsReached(t *testing.T) {
	var offsets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, path, r.URL.Path)
		offsets = append(offsets, r.URL.Query().Get("offset")+"/"+r.URL.Query().Get("limit"))
		w.Header().Set("X-Total-Count", "3")
		if r.URL.Query().Get("offset") == "0" {
			_, _ = w.Write([]byte("[" + specJSON("a") + "," + specJSON("b") + "]"))
			return
		}
		_, _ = w.Write([]byte("[" + specJSON("c") + "]"))
	}))
	defer srv.Close()

	specs, err := catalogclient.New(srv.URL + "/").ListSpecifications(context.Background())

	require.NoError(t, err)
	assert.Equal(t, []string{"0/500", "2/500"}, offsets)
	require.Len(t, specs, 3)
	assert.Equal(t, "c", specs[2].ID)
}

func TestListSpecifications_ACatalogWithNoSpecifications(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Total-Count", "0")
		_, _ = w.Write([]byte("[]"))
	}))
	defer srv.Close()

	specs, err := catalogclient.New(srv.URL).ListSpecifications(context.Background())

	require.NoError(t, err)
	assert.Empty(t, specs)
}

func TestListSpecifications_Failures(t *testing.T) {
	serve := func(status int, total, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if total != "" {
				w.Header().Set("X-Total-Count", total)
			}
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		}))
	}
	tests := []struct {
		name   string
		srv    *httptest.Server
		errMsg string
	}{
		{"an error status", serve(500, "1", `{}`), "answered 500"},
		{"a body that is not a list", serve(200, "1", `{`), "not a specification list"},
		{"no total", serve(200, "", `[]`), "no X-Total-Count"},
		{"a specification that cannot be stored", serve(200, "1", `[{"id":"x"}]`), "invalid order event"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			defer tc.srv.Close()
			_, err := catalogclient.New(tc.srv.URL).ListSpecifications(context.Background())
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.errMsg)
		})
	}
}

func TestListSpecifications_UnreachableAndBadURL(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()

	_, err := catalogclient.New(url).ListSpecifications(context.Background())
	assert.Error(t, err, "an unreachable catalog is an error for the caller to retry")

	_, err = catalogclient.New("http://bad host").ListSpecifications(context.Background())
	assert.Error(t, err)
}

// A catalog that never reaches its total (it keeps answering a full page) cannot loop forever.
func TestListSpecifications_GivesUpAfterTooManyPages(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Total-Count", strconv.Itoa(1<<30))
		_, _ = w.Write([]byte("[" + specJSON("a") + "]"))
	}))
	defer srv.Close()

	_, err := catalogclient.New(srv.URL).ListSpecifications(context.Background())

	require.Error(t, err)
	assert.Contains(t, err.Error(), "more than")
}
