package inventory_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/recommendation/internal/adapter/inventory"
	"tmf/services/recommendation/internal/core/domain"
)

type stubTokens struct {
	token string
	err   error
}

func (s stubTokens) Token(context.Context) (string, error) { return s.token, s.err }

var tokens = stubTokens{token: "svc-token"}

func TestHeldOfferingsPresentsItsServiceTokenAndStopsWithoutOne(t *testing.T) {
	var auth []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth = append(auth, r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()

	_, err := inventory.New(srv.URL, srv.Client(), tokens).HeldOfferings(context.Background(), "c")
	require.NoError(t, err)
	assert.Equal(t, []string{"Bearer svc-token"}, auth)

	_, err = inventory.New(srv.URL, srv.Client(), stubTokens{err: errors.New("idp down")}).HeldOfferings(context.Background(), "c")
	require.ErrorIs(t, err, domain.ErrDependency)
	assert.Len(t, auth, 1, "no request is sent without a token")
}

func TestHeldOfferingsReadsTheCustomersProducts(t *testing.T) {
	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/tmf-api/productInventory/v4/product", r.URL.Path)
		gotQuery = r.URL.RawQuery
		w.Header().Set("X-Total-Count", "5")
		_, _ = w.Write([]byte(`[
		 {"status":"created","productOffering":{"id":"fiber"}},
		 {"status":"Terminated","productOffering":{"id":"old"}},
		 {"status":"cancelled","productOffering":{"id":"old2"}},
		 {"status":"created"},
		 {"status":"created","productOffering":{"id":""}}]`))
	}))
	defer srv.Close()

	ids, err := inventory.New(srv.URL+"/", srv.Client(), tokens).HeldOfferings(context.Background(), "cust 1&x")
	require.NoError(t, err)
	assert.Equal(t, []string{"fiber"}, ids)
	assert.Equal(t, "limit=500&offset=0&relatedParty.id=cust+1%26x", gotQuery, "the customer id is escaped into one parameter")
}

func TestHeldOfferingsFollowsThePaging(t *testing.T) {
	var offsets []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		off := r.URL.Query().Get("offset")
		offsets = append(offsets, off)
		w.Header().Set("X-Total-Count", "501")
		if off == "0" {
			_, _ = w.Write([]byte(`[{"status":"created","productOffering":{"id":"a"}}]`))
			return
		}
		_, _ = w.Write([]byte(`[{"status":"created","productOffering":{"id":"b"}}]`))
	}))
	defer srv.Close()
	ids, err := inventory.New(srv.URL, srv.Client(), tokens).HeldOfferings(context.Background(), "c")
	require.NoError(t, err)
	assert.Equal(t, []string{"a", "b"}, ids)
	assert.Equal(t, []string{"0", "500"}, offsets)
}

func TestHeldOfferingsStopsOnAnEmptyPageOrMissingTotal(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("X-Total-Count", "9999")
		_, _ = w.Write([]byte(`[]`))
	}))
	defer srv.Close()
	ids, err := inventory.New(srv.URL, srv.Client(), tokens).HeldOfferings(context.Background(), "c")
	require.NoError(t, err)
	assert.Empty(t, ids)
	assert.Equal(t, 1, calls)

	srv2 := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`[{"status":"created","productOffering":{"id":"a"}}]`))
	}))
	defer srv2.Close()
	ids, err = inventory.New(srv2.URL, srv2.Client(), tokens).HeldOfferings(context.Background(), "c")
	require.NoError(t, err)
	assert.Equal(t, []string{"a"}, ids)
}

func TestHeldOfferingsGivesUpOnEndlessPaging(t *testing.T) {
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("X-Total-Count", strconv.Itoa(1<<30))
		_, _ = w.Write([]byte(`[{"status":"created","productOffering":{"id":"a"}}]`))
	}))
	defer srv.Close()
	_, err := inventory.New(srv.URL, srv.Client(), tokens).HeldOfferings(context.Background(), "c")
	assert.ErrorIs(t, err, domain.ErrDependency)
	assert.Equal(t, 20, calls)
}

func TestHeldOfferingsFailuresAreDependencyErrors(t *testing.T) {
	status := func(code int, body string) *httptest.Server {
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(body))
		}))
	}
	for name, srv := range map[string]*httptest.Server{
		"500":     status(500, `{}`),
		"garbage": status(200, `nope`),
		"object":  status(200, `{"a":1}`),
	} {
		_, err := inventory.New(srv.URL, srv.Client(), tokens).HeldOfferings(context.Background(), "c")
		assert.ErrorIs(t, err, domain.ErrDependency, name)
		srv.Close()
	}

	// Unreachable, and an unparsable base URL.
	dead := httptest.NewServer(http.NotFoundHandler())
	url := dead.URL
	dead.Close()
	_, err := inventory.New(url, http.DefaultClient, tokens).HeldOfferings(context.Background(), "c")
	assert.ErrorIs(t, err, domain.ErrDependency)
	_, err = inventory.New("http://bad host", http.DefaultClient, tokens).HeldOfferings(context.Background(), "c")
	assert.ErrorIs(t, err, domain.ErrDependency)
}
