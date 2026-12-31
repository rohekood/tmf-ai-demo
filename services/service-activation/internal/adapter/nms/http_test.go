package nms_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/adapter/nms"
	"tmf/services/service-activation/internal/core/domain"
)

var templates = map[string]nms.Template{
	"RFS_GPON": {Profile: "gpon-residential", Parameters: map[string]string{"vlan": "vlanId"}},
}

func newAdapterWith(t *testing.T, url string, tweak func(*nms.HTTPConfig)) *nms.HTTP {
	t.Helper()
	cfg := nms.HTTPConfig{
		BaseURL: url, Templates: templates, ApplyTimeout: 2 * time.Second, TestTimeout: 2 * time.Second,
		RollbackTimeout: 2 * time.Second, Attempts: 3, Backoff: time.Millisecond,
	}
	if tweak != nil {
		tweak(&cfg)
	}
	a, err := nms.NewHTTP(cfg)
	require.NoError(t, err)
	return a
}

func newAdapter(t *testing.T, url string) *nms.HTTP { return newAdapterWith(t, url, nil) }

func gpon(id string, c ...domain.Characteristic) domain.ActivationRequest {
	r := req(id, "RFS_GPON")
	r.ServiceOrderID, r.ItemID, r.SagaID, r.Characteristics = "so", "1.1", "saga", c
	return r
}

// stub answers every request with the handler and counts them.
func stub(t *testing.T, h http.HandlerFunc) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	var n atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n.Add(1)
		h(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &n
}

func status(code int, body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(code)
		_, _ = w.Write([]byte(body))
	}
}

func TestNewHTTP_RejectsAnUnusableConfiguration(t *testing.T) {
	good := nms.HTTPConfig{BaseURL: "https://nms.example", ApplyTimeout: 1, TestTimeout: 1, RollbackTimeout: 1, Attempts: 1}
	_, err := nms.NewHTTP(good)
	require.NoError(t, err)

	for name, tweak := range map[string]func(*nms.HTTPConfig){
		"no url":           func(c *nms.HTTPConfig) { c.BaseURL = "" },
		"not a url":        func(c *nms.HTTPConfig) { c.BaseURL = "://x" },
		"wrong scheme":     func(c *nms.HTTPConfig) { c.BaseURL = "ftp://nms.example" },
		"no host":          func(c *nms.HTTPConfig) { c.BaseURL = "https://" },
		"apply timeout":    func(c *nms.HTTPConfig) { c.ApplyTimeout = 0 },
		"test timeout":     func(c *nms.HTTPConfig) { c.TestTimeout = -1 },
		"rollback timeout": func(c *nms.HTTPConfig) { c.RollbackTimeout = 0 },
		"attempts":         func(c *nms.HTTPConfig) { c.Attempts = 0 },
	} {
		t.Run(name, func(t *testing.T) {
			c := good
			tweak(&c)
			_, err := nms.NewHTTP(c)
			assert.Error(t, err)
		})
	}
}

func TestNewHTTP_RefusesATokenOverClearTextUnlessTheHostIsLoopback(t *testing.T) {
	cfg := func(base, token string) nms.HTTPConfig {
		return nms.HTTPConfig{BaseURL: base, Token: token, ApplyTimeout: 1, TestTimeout: 1, RollbackTimeout: 1, Attempts: 1}
	}
	for _, base := range []string{"http://nms.example", "http://10.0.0.5:8080", "http://nms.example:80/api"} {
		_, err := nms.NewHTTP(cfg(base, "s3cret"))
		assert.ErrorContains(t, err, "must be https", base)
	}
	for _, c := range []nms.HTTPConfig{
		cfg("https://nms.example", "s3cret"),
		cfg("http://127.0.0.1:8080", "s3cret"),
		cfg("http://[::1]:8080", "s3cret"),
		cfg("http://localhost:8080", "s3cret"),
		cfg("http://LocalHost", "s3cret"),
		cfg("http://nms.example", ""),
	} {
		_, err := nms.NewHTTP(c)
		assert.NoError(t, err, c.BaseURL)
	}
}

func TestPathSegments_DotsAndEmptyValuesAreRefusedWithoutAskingTheNetwork(t *testing.T) {
	srv, calls := stub(t, status(http.StatusOK, `{"ref":"cfg-1","passed":true}`))
	a := newAdapter(t, srv.URL)
	ctx := context.Background()

	for _, bad := range []string{"", ".", ".."} {
		_, err := a.Apply(ctx, gpon(bad))
		assert.ErrorIs(t, err, domain.ErrRejected, "apply %q", bad)
		_, err = a.Test(ctx, gpon("so:1"), bad)
		assert.ErrorIs(t, err, domain.ErrRejected, "test %q", bad)
		assert.ErrorIs(t, a.Rollback(ctx, bad), domain.ErrRejected, "rollback %q", bad)
	}
	assert.Zero(t, calls.Load(), "nothing was sent")

	_, err := a.Apply(ctx, gpon("so:1"))
	require.NoError(t, err, "an ordinary id still works")
	assert.EqualValues(t, 1, calls.Load())
}

func TestApply_AReferenceOfDotsIsUnusable(t *testing.T) {
	for _, ref := range []string{".", ".."} {
		srv, _ := stub(t, status(http.StatusOK, `{"ref":"`+ref+`"}`))
		_, err := newAdapter(t, srv.URL).Apply(context.Background(), gpon("so:1"))
		assert.ErrorContains(t, err, "without a usable configuration reference", ref)
		assert.NotErrorIs(t, err, domain.ErrRejected, "the network may answer better next time")
	}
}

func TestParseTemplates(t *testing.T) {
	got, err := nms.ParseTemplates([]byte(`{"RFS_GPON":{"profile":"p","parameters":{"a":"b"}}}`))
	require.NoError(t, err)
	assert.Equal(t, map[string]nms.Template{"RFS_GPON": {Profile: "p", Parameters: map[string]string{"a": "b"}}}, got)

	for name, in := range map[string]string{
		"not json":      `[`,
		"no profile":    `{"RFS_GPON":{"parameters":{}}}`,
		"blank spec id": `{" ":{"profile":"p"}}`,
	} {
		_, err := nms.ParseTemplates([]byte(in))
		assert.Error(t, err, name)
	}
}

func TestApply_SendsTheTemplateAndTheCredential(t *testing.T) {
	var got struct {
		method, path, auth, contentType string
		body                            map[string]any
	}
	srv, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		got.method, got.path, got.auth, got.contentType = r.Method, r.URL.EscapedPath(), r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&got.body)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"ref":"cfg-1"}`))
	})
	a := newAdapterWith(t, srv.URL+"/", func(c *nms.HTTPConfig) { c.Token = "s3cret" })

	ref, err := a.Apply(context.Background(), gpon("so:1.1", domain.Characteristic{Name: "vlan", Value: "100"}, domain.Characteristic{Name: "speed", Value: "1G"}))

	require.NoError(t, err)
	assert.Equal(t, "cfg-1", ref)
	assert.Equal(t, http.MethodPut, got.method)
	assert.Equal(t, "/v1/configurations/so:1.1", got.path, "the external id is the idempotency key in the URL")
	assert.Equal(t, "Bearer s3cret", got.auth)
	assert.Equal(t, "application/json", got.contentType)
	assert.Equal(t, "gpon-residential", got.body["profile"])
	assert.Equal(t, map[string]any{"vlanId": "100", "speed": "1G"}, got.body["parameters"], "a listed characteristic is renamed, the others keep their name")
	assert.Equal(t, "so:1.1", got.body["externalId"])
	assert.Equal(t, "saga", got.body["sagaId"])
}

func TestApply_NoTokenSendsNoAuthorization(t *testing.T) {
	fake := newFakeNMS(t)
	_, err := newAdapter(t, fake.URL).Apply(context.Background(), gpon("so:1"))
	require.NoError(t, err)
	assert.Equal(t, []string{""}, fake.auth)
}

func TestApply_EscapesTheExternalIDInThePath(t *testing.T) {
	var path string
	srv, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.EscapedPath()
		_, _ = w.Write([]byte(`{"ref":"x"}`))
	})
	_, err := newAdapter(t, srv.URL).Apply(context.Background(), gpon("a/b c"))
	require.NoError(t, err)
	assert.Equal(t, "/v1/configurations/a%2Fb%20c", path)
}

func TestApply_ASpecificationWithoutATemplateIsRefused(t *testing.T) {
	srv, calls := stub(t, status(200, `{"ref":"x"}`))
	_, err := newAdapter(t, srv.URL).Apply(context.Background(), req("so:1", "RFS_UNKNOWN"))
	require.ErrorIs(t, err, domain.ErrRejected)
	assert.Contains(t, err.Error(), "RFS_UNKNOWN")
	assert.Zero(t, calls.Load(), "the network is not asked")
}

func TestApply_Refusals(t *testing.T) {
	for _, code := range []int{400, 409, 422} {
		srv, calls := stub(t, status(code, `{"detail":"no capacity\non port 3"}`))
		_, err := newAdapter(t, srv.URL).Apply(context.Background(), gpon("so:1"))
		require.ErrorIs(t, err, domain.ErrRejected, code)
		assert.Contains(t, err.Error(), "no capacity on port 3", "the detail is kept on one line")
		assert.EqualValues(t, 1, calls.Load(), "a definite refusal is not retried")
	}
	srv, _ := stub(t, status(409, "not json"))
	_, err := newAdapter(t, srv.URL).Apply(context.Background(), gpon("so:1"))
	require.ErrorIs(t, err, domain.ErrRejected)
	assert.Contains(t, err.Error(), "conflict", "the status text stands in for a missing detail")

	srv, _ = stub(t, status(422, `{"detail":"`+strings.Repeat("x", 500)+`"}`))
	_, err = newAdapter(t, srv.URL).Apply(context.Background(), gpon("so:1"))
	assert.Less(t, len(err.Error()), 300, "the detail is cut")
}

func TestApply_TransientFailuresAreRetriedWithinTheCall(t *testing.T) {
	for _, code := range []int{408, 429, 500, 503} {
		var n atomic.Int32
		srv, _ := stub(t, func(w http.ResponseWriter, _ *http.Request) {
			if n.Add(1) < 3 {
				w.WriteHeader(code)
				return
			}
			_, _ = w.Write([]byte(`{"ref":"cfg-9"}`))
		})
		ref, err := newAdapter(t, srv.URL).Apply(context.Background(), gpon("so:1"))
		require.NoError(t, err, code)
		assert.Equal(t, "cfg-9", ref)
		assert.EqualValues(t, 3, n.Load())
	}
}

func TestApply_WhenTheAttemptsRunOutTheErrorIsTransient(t *testing.T) {
	srv, calls := stub(t, status(503, ""))
	_, err := newAdapter(t, srv.URL).Apply(context.Background(), gpon("so:1"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrRejected)
	assert.EqualValues(t, 3, calls.Load())
}

func TestApply_UnexpectedAnswersAreTransient(t *testing.T) {
	for name, h := range map[string]http.HandlerFunc{
		"credential refused": status(401, ""),
		"not found":          status(404, ""),
		"no reference":       status(200, `{}`),
		"not json":           status(200, `ok`),
		"reference too long": status(200, `{"ref":"`+strings.Repeat("r", 257)+`"}`),
		"body cut short": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "100")
			_, _ = w.Write([]byte(`{"ref"`))
		},
	} {
		srv, _ := stub(t, h)
		_, err := newAdapterWith(t, srv.URL, func(c *nms.HTTPConfig) { c.Attempts = 1 }).Apply(context.Background(), gpon("so:1"))
		require.Error(t, err, name)
		assert.NotErrorIs(t, err, domain.ErrRejected, name)
	}
}

func TestCalls_ASlowNetworkEndsAtTheDeadline(t *testing.T) {
	release := make(chan struct{})
	srv, _ := stub(t, func(_ http.ResponseWriter, r *http.Request) {
		select {
		case <-release:
		case <-r.Context().Done():
		}
	})
	defer close(release)
	a := newAdapterWith(t, srv.URL, func(c *nms.HTTPConfig) {
		c.ApplyTimeout, c.TestTimeout, c.RollbackTimeout, c.Attempts, c.Backoff = 100*time.Millisecond, 100*time.Millisecond, 100*time.Millisecond, 5, 200*time.Millisecond
	})
	ctx := context.Background()

	start := time.Now()
	_, err := a.Apply(ctx, gpon("so:1"))
	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrRejected, "a timeout is not a refusal")
	assert.ErrorIs(t, err, context.DeadlineExceeded)
	_, err = a.Test(ctx, gpon("so:1"), "ref")
	assert.Error(t, err)
	assert.Error(t, a.Rollback(ctx, "ref"))
	assert.Less(t, time.Since(start), time.Second, "three calls of 100ms each, no attempt waits past the deadline")
}

func TestTest_Answers(t *testing.T) {
	var path, method string
	srv, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
		path, method = r.URL.EscapedPath(), r.Method
		_, _ = w.Write([]byte(`{"passed":false,"detail":"no sync"}`))
	})
	res, err := newAdapter(t, srv.URL).Test(context.Background(), gpon("so:1"), "cfg/1")
	require.NoError(t, err)
	assert.False(t, res.Passed)
	assert.Equal(t, "no sync", res.Detail)
	assert.Equal(t, http.MethodPost, method)
	assert.Equal(t, "/v1/configurations/cfg%2F1/tests", path)

	for name, h := range map[string]http.HandlerFunc{
		"unknown reference": status(404, ""),
		"no result":         status(200, `{"detail":"x"}`),
		"not json":          status(200, `x`),
		"refused":           status(422, `{"detail":"x"}`),
	} {
		srv, _ := stub(t, h)
		_, err := newAdapterWith(t, srv.URL, func(c *nms.HTTPConfig) { c.Attempts = 1 }).Test(context.Background(), gpon("so:1"), "ref")
		require.Error(t, err, name)
		assert.NotErrorIs(t, err, domain.ErrRejected, name+": a test that could not run is retried, never a refusal")
	}
}

func TestRollback_Answers(t *testing.T) {
	var method, path string
	for _, code := range []int{200, 202, 204, 404} {
		srv, _ := stub(t, func(w http.ResponseWriter, r *http.Request) {
			method, path = r.Method, r.URL.EscapedPath()
			w.WriteHeader(code)
		})
		require.NoError(t, newAdapter(t, srv.URL).Rollback(context.Background(), "cfg-1"), code)
		assert.Equal(t, http.MethodDelete, method)
		assert.Equal(t, "/v1/configurations/cfg-1", path)
	}

	srv, calls := stub(t, status(409, `{"detail":"in use by a live session"}`))
	err := newAdapter(t, srv.URL).Rollback(context.Background(), "cfg-1")
	require.ErrorIs(t, err, domain.ErrRejected)
	assert.Contains(t, err.Error(), "in use by a live session")
	assert.EqualValues(t, 1, calls.Load())

	srv, _ = stub(t, status(401, ""))
	err = newAdapter(t, srv.URL).Rollback(context.Background(), "cfg-1")
	require.Error(t, err)
	assert.NotErrorIs(t, err, domain.ErrRejected)
}
