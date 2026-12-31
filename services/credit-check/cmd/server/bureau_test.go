package main

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	prabbit "tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/bureau/standin"
	"tmf/services/credit-check/internal/core/domain"
)

func bureauEnv(kv map[string]string) func(string) string {
	return func(k string) string { return kv[k] }
}

func TestReadBureauConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string // error text, empty: accepted
	}{
		"default is the stand-in outside production": {nil, ""},
		"named stand-in":     {map[string]string{"CREDIT_BUREAU_PROVIDER": " StandIn "}, ""},
		"staging may run it": {map[string]string{"APP_ENV": "staging"}, ""},
		"unknown provider":   {map[string]string{"CREDIT_BUREAU_PROVIDER": "acme"}, `CREDIT_BUREAU_PROVIDER "acme" is unknown`},
		"unknown provider is refused in production too": {map[string]string{"CREDIT_BUREAU_PROVIDER": "acme", "APP_ENV": "production"}, "is unknown"},
		"production refuses the default":                {map[string]string{"APP_ENV": "production"}, "refused with APP_ENV=production"},
		"production refuses the named stand-in":         {map[string]string{"APP_ENV": " Production ", "CREDIT_BUREAU_PROVIDER": "standin"}, "refused with APP_ENV=production"},
		"prod is production too":                        {map[string]string{"APP_ENV": "PROD"}, "refused with APP_ENV=production"},
		"production refuses with the override false":    {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "false"}, "refused with APP_ENV=production"},
		"production accepts the explicit override":      {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true"}, ""},
		"production rejects a malformed override":       {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "yes please"}, "CREDIT_BUREAU_ALLOW_STANDIN must be true or false"},
		"the override means nothing outside production": {map[string]string{"CREDIT_BUREAU_ALLOW_STANDIN": "garbage"}, ""},
		"a timeout":                   {map[string]string{"CREDIT_BUREAU_TIMEOUT": "1500ms"}, ""},
		"the longest timeout":         {map[string]string{"CREDIT_BUREAU_TIMEOUT": "8s"}, ""},
		"a timeout over the bound":    {map[string]string{"CREDIT_BUREAU_TIMEOUT": "8001ms"}, "is too long: at most 8s"},
		"a timeout over the BFF wait": {map[string]string{"CREDIT_BUREAU_TIMEOUT": "15s"}, "is too long: at most 8s"},
		"a bad timeout":               {map[string]string{"CREDIT_BUREAU_TIMEOUT": "soon"}, `invalid CREDIT_BUREAU_TIMEOUT "soon"`},
		"a zero timeout":              {map[string]string{"CREDIT_BUREAU_TIMEOUT": "0s"}, "invalid CREDIT_BUREAU_TIMEOUT"},
		"a bad delay":                 {map[string]string{"CREDIT_BUREAU_STANDIN_DELAY": "slow"}, "CREDIT_BUREAU_STANDIN_DELAY must be a non-negative duration"},
		"a negative delay":            {map[string]string{"CREDIT_BUREAU_STANDIN_DELAY": "-1s"}, "must be a non-negative duration"},
		"fixtures outside production": {map[string]string{"CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS": "a", "CREDIT_BUREAU_STANDIN_SLOW_IDS": "b", "CREDIT_BUREAU_STANDIN_DELAY": "2s"}, ""},
		"production refuses unavailable ids even allowed": {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true", "CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS": "a"}, "CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS is refused with APP_ENV=production"},
		"production refuses slow ids even allowed":        {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true", "CREDIT_BUREAU_STANDIN_SLOW_IDS": "a"}, "CREDIT_BUREAU_STANDIN_SLOW_IDS is refused with APP_ENV=production"},
		"production refuses the delay even allowed":       {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true", "CREDIT_BUREAU_STANDIN_DELAY": "1s"}, "CREDIT_BUREAU_STANDIN_DELAY is refused with APP_ENV=production"},
		"blank fixture lists are no fixture":              {map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true", "CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS": " , "}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, err := readBureauConfig(bureauEnv(tc.env))
			if tc.want == "" {
				require.NoError(t, err)
				assert.Equal(t, bureauStandIn, cfg.provider)
				return
			}
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.want)
		})
	}
}

func TestReadBureauConfigValues(t *testing.T) {
	cfg, err := readBureauConfig(bureauEnv(nil))
	require.NoError(t, err)
	assert.Equal(t, 3*time.Second, cfg.timeout, "the contract's recommended deadline")
	assert.Empty(t, cfg.standin.UnavailableIDs)

	cfg, err = readBureauConfig(bureauEnv(map[string]string{
		"CREDIT_BUREAU_TIMEOUT": "750ms", "CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS": " a, ,b ", "CREDIT_BUREAU_STANDIN_SLOW_IDS": "c", "CREDIT_BUREAU_STANDIN_DELAY": "2s"}))
	require.NoError(t, err)
	assert.Equal(t, 750*time.Millisecond, cfg.timeout)
	assert.Equal(t, standin.Options{UnavailableIDs: []string{"a", "b"}, SlowIDs: []string{"c"}, Delay: 2 * time.Second}, cfg.standin)
}

func TestReadBureauConfigWarnsWhenTheStandInRunsInProduction(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(old) })

	_, err := readBureauConfig(bureauEnv(map[string]string{"APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true"}))
	require.NoError(t, err)
	assert.Contains(t, buf.String(), "running the stand-in credit bureau in production")

	buf.Reset()
	_, err = readBureauConfig(bureauEnv(nil))
	require.NoError(t, err)
	assert.Empty(t, buf.String())
}

func TestNewBureauIsTheStandIn(t *testing.T) {
	cfg, err := readBureauConfig(bureauEnv(map[string]string{"CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS": "down"}))
	require.NoError(t, err)
	b := cfg.newBureau(noHistory{})
	assert.IsType(t, &standin.StandIn{}, b)
	_, err = b.Lookup(context.Background(), domain.BureauQuery{CustomerID: "down", Currency: "EUR"})
	require.ErrorIs(t, err, standin.ErrUnavailable)
}

type noHistory struct{}

func (noHistory) Find(context.Context, string) (domain.CreditHistory, error) {
	return domain.CreditHistory{}, nil
}

// run refuses a bad bureau choice at once, before it opens the database or the broker.
func TestRun_RefusesTheStandInBureauInProductionBeforeConnecting(t *testing.T) {
	unreachable := map[string]string{"DB_URL": "postgres://unreachable.invalid/x", "RABBITMQ_URL": "amqp://unreachable.invalid/"}
	for name, extra := range map[string]struct {
		env  map[string]string
		want string
	}{
		"the stand-in":            {map[string]string{"APP_ENV": "production"}, "refused with APP_ENV=production"},
		"an unknown provider":     {map[string]string{"CREDIT_BUREAU_PROVIDER": "acme"}, "is unknown"},
		"a fixture, even allowed": {map[string]string{"APP_ENV": "prod", "CREDIT_BUREAU_ALLOW_STANDIN": "true", "CREDIT_BUREAU_STANDIN_SLOW_IDS": "x"}, "CREDIT_BUREAU_STANDIN_SLOW_IDS is refused"},
	} {
		t.Run(name, func(t *testing.T) {
			env := map[string]string{}
			for k, v := range unreachable {
				env[k] = v
			}
			for k, v := range extra.env {
				env[k] = v
			}
			err := run(context.Background(), bureauEnv(env))
			require.Error(t, err)
			assert.Contains(t, err.Error(), extra.want)
		})
	}
}

// A bureau that cannot answer sends the order to review (never an approval, never an internal
// error); the platform's own facts still decline what they decline, and an exempt customer never
// reaches the bureau. The bureau's fixtures are the stand-in's.
func TestRun_BureauOutageGivesAReferralEndToEnd(t *testing.T) {
	dbURL := newDatabase(t, "credit_bureau")
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, testEnv(map[string]string{"DB_URL": dbURL, "CREDIT_BUREAU_TIMEOUT": "300ms",
			"CREDIT_BUREAU_STANDIN_UNAVAILABLE_IDS": "down-1, down-2, vip-down", "CREDIT_BUREAU_STANDIN_SLOW_IDS": "slow-1",
			"CREDIT_EXEMPT_CUSTOMER_IDS": "vip-down"}))
	}()
	waitProbe(t, probePort(), "/readyz", http.StatusOK)
	seedHistory(t, dbURL, "('down-2', NULL, 2, 0)", "('slow-1', NULL, 0, 100)")

	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	ask := func(id string) map[string]any {
		return askCreditCheck(t, client, map[string]any{"customerId": id, "monthlyAmount": 49.9})
	}

	assert.Equal(t, "approved", ask("fine")["decision"], "the bureau answers for everyone else")

	down := ask("down-1")
	assert.Equal(t, "referred", down["decision"])
	assert.Equal(t, []any{"BUREAU_UNAVAILABLE"}, down["reasons"])
	assert.NotContains(t, down, "error")

	declined := ask("down-2")
	assert.Equal(t, "declined", declined["decision"], "the platform's own facts decline without the bureau")
	assert.Equal(t, []any{"PRIOR_DEFAULTS"}, declined["reasons"])

	start := time.Now()
	slow := ask("slow-1")
	assert.Less(t, time.Since(start), 5*time.Second, "the bureau's deadline, not a minute")
	assert.Equal(t, "referred", slow["decision"])
	assert.Equal(t, []any{"ARREARS", "BUREAU_UNAVAILABLE"}, slow["reasons"])

	vip := ask("vip-down")
	assert.Equal(t, "approved", vip["decision"])
	assert.Equal(t, []any{"EXEMPT_CUSTOMER"}, vip["reasons"])

	cancel()
	require.NoError(t, <-done)
}

// With the override the stand-in starts in production (and answers like anywhere else).
func TestRun_StartsTheStandInInProductionWithTheOverride(t *testing.T) {
	probePort := boundProbePort(t)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, testEnv(map[string]string{"DB_URL": newDatabase(t, "credit_prod"), "APP_ENV": "production", "CREDIT_BUREAU_ALLOW_STANDIN": "true",
			"AUTH_ISSUER_URL": "https://issuer.example/", "ERASURE_REF_KEY": testRefKey}))
	}()
	waitProbe(t, probePort(), "/readyz", http.StatusOK)

	client, err := prabbit.NewRPCClient(testRabbitURL)
	require.NoError(t, err)
	defer func() { _ = client.Close() }()
	got := askCreditCheck(t, client, map[string]any{"customerId": "c-1", "monthlyAmount": 49.9})
	assert.Equal(t, "approved", got["decision"])

	cancel()
	require.NoError(t, <-done)
}
