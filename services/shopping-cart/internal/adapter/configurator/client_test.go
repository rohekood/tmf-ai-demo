package configurator_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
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

// breakerClient is a client with a fake clock whose server counts calls and answers by status.
func breakerClient(t *testing.T, status *int, calls *int, now *time.Time) *configurator.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		*calls++
		if *status == http.StatusOK {
			_, _ = w.Write([]byte(`{"state":"valid"}`))
			return
		}
		w.WriteHeader(*status)
	}))
	t.Cleanup(srv.Close)
	return configurator.NewClient(srv.URL, time.Second,
		configurator.WithBreaker(2, 10*time.Second), configurator.WithClock(func() time.Time { return *now }))
}

func TestCheck_BreakerFailsFastThenProbesAndCloses(t *testing.T) {
	status, calls, now := http.StatusBadGateway, 0, time.Unix(1000, 0)
	c := breakerClient(t, &status, &calls, &now)
	ctx := context.Background()

	require.ErrorIs(t, c.Check(ctx, lines), ports.ErrConfiguratorUnavailable)
	require.ErrorIs(t, c.Check(ctx, lines), ports.ErrConfiguratorUnavailable)
	assert.Equal(t, 2, calls, "two failures open the breaker")

	err := c.Check(ctx, lines)
	require.ErrorIs(t, err, ports.ErrConfiguratorUnavailable)
	assert.False(t, rabbitmq.IsPermanent(err), "retryable: the configurator may come back")
	assert.Contains(t, err.Error(), "circuit open")
	assert.Equal(t, 2, calls, "open: no call")

	now = now.Add(9 * time.Second)
	require.ErrorIs(t, c.Check(ctx, lines), ports.ErrConfiguratorUnavailable)
	assert.Equal(t, 2, calls, "still inside the cooldown")

	now = now.Add(2 * time.Second) // cooldown passed: one probe
	require.ErrorIs(t, c.Check(ctx, lines), ports.ErrConfiguratorUnavailable)
	assert.Equal(t, 3, calls)
	require.ErrorIs(t, c.Check(ctx, lines), ports.ErrConfiguratorUnavailable)
	assert.Equal(t, 3, calls, "a failed probe reopens it for another cooldown")

	now = now.Add(11 * time.Second)
	status = http.StatusOK
	require.NoError(t, c.Check(ctx, lines))
	require.NoError(t, c.Check(ctx, lines))
	assert.Equal(t, 5, calls, "a verdict closes the breaker")
}

func TestCheck_BreakerCountsOnlyConsecutiveNoVerdicts(t *testing.T) {
	status, calls, now := http.StatusBadGateway, 0, time.Unix(1000, 0)
	c := breakerClient(t, &status, &calls, &now)
	ctx := context.Background()

	require.Error(t, c.Check(ctx, lines))
	status = http.StatusBadRequest // answered: the service is up, the request is refused
	err := c.Check(ctx, lines)
	require.Error(t, err)
	assert.True(t, rabbitmq.IsPermanent(err))
	status = http.StatusBadGateway
	require.Error(t, c.Check(ctx, lines))
	require.Error(t, c.Check(ctx, lines)) // this is the second consecutive failure: opens
	assert.Equal(t, 4, calls)
	require.Error(t, c.Check(ctx, lines))
	assert.Equal(t, 4, calls)
}

func TestCheck_CallerGivingUpDoesNotCountTowardTheBreaker(t *testing.T) {
	status, calls, now := http.StatusOK, 0, time.Unix(1000, 0)
	c := breakerClient(t, &status, &calls, &now)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	for i := 0; i < 5; i++ {
		require.ErrorIs(t, c.Check(ctx, lines), ports.ErrConfiguratorUnavailable)
	}
	require.NoError(t, c.Check(context.Background(), lines), "five cancelled checks did not open it")
}

// With the cooldown passed, exactly one probe reaches the configurator while it hangs; concurrent
// checks fail fast. Deterministic: the clock is fixed, the probe is held in the server until the
// others have all returned.
func TestCheck_HalfOpenLetsOnlyOneProbeThroughWhileItIsInFlight(t *testing.T) {
	const others = 20
	var calls atomic.Int32
	var healthy atomic.Bool
	entered, release := make(chan struct{}), make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		switch calls.Add(1) {
		case 1, 2: // the two failures that open the breaker
			w.WriteHeader(http.StatusBadGateway)
		case 3: // the probe: hangs until released
			close(entered)
			<-release
			_, _ = w.Write([]byte(`{"state":"valid"}`))
		default: // a second probe leaking through (the bug) answers at once; after the probe, healthy
			if healthy.Load() {
				_, _ = w.Write([]byte(`{"state":"valid"}`))
				return
			}
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	// Registered after (so run before) srv.Close: a failing require must not leave the held handler
	// blocking the server shutdown.
	t.Cleanup(srv.Close)
	var releaseOnce sync.Once
	releaseProbe := func() { releaseOnce.Do(func() { close(release) }) }
	t.Cleanup(releaseProbe)
	now := time.Unix(1000, 0)
	clock := func() time.Time { return now }
	c := configurator.NewClient(srv.URL, 10*time.Second,
		configurator.WithBreaker(2, 10*time.Second), configurator.WithClock(func() time.Time { return clock() }))
	ctx := context.Background()
	require.Error(t, c.Check(ctx, lines))
	require.Error(t, c.Check(ctx, lines))
	now = now.Add(11 * time.Second) // cooldown passed; no goroutine runs yet, so this write is ordered

	probeErr := make(chan error, 1)
	go func() { probeErr <- c.Check(ctx, lines) }()
	select { // the probe is in flight; fail fast if it never gets there
	case <-entered:
	case err := <-probeErr:
		t.Fatalf("the probe returned before reaching the configurator: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the probe to reach the configurator")
	}

	var wg sync.WaitGroup
	errs := make([]error, others)
	for i := range errs {
		wg.Add(1)
		go func() { defer wg.Done(); errs[i] = c.Check(ctx, lines) }()
	}
	wg.Wait()
	for _, err := range errs {
		require.ErrorIs(t, err, ports.ErrConfiguratorUnavailable)
		assert.Contains(t, err.Error(), "circuit open", "must fail fast, not probe")
	}
	assert.EqualValues(t, 3, calls.Load(), "only the one probe reached the configurator")

	releaseProbe()
	select {
	case err := <-probeErr:
		require.NoError(t, err)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for the probe to finish")
	}
	healthy.Store(true)
	require.NoError(t, c.Check(ctx, lines), "the probe's verdict closed the breaker")
}
