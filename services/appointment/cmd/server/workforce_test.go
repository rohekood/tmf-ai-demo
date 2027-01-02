package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/appointment/internal/adapter/repository"
	"tmf/services/appointment/internal/adapter/workforce/standin"
	"tmf/services/appointment/internal/core/domain"
	"tmf/services/appointment/internal/core/ports"
	"tmf/services/appointment/internal/usecase"
)

func TestReadWorkforceConfig(t *testing.T) {
	for name, tc := range map[string]struct {
		env     map[string]string
		want    workforceConfig
		wantErr string
	}{
		"unset is the stand-in":                    {nil, workforceConfig{provider: "standin"}, ""},
		"the name is trimmed and case-insensitive": {map[string]string{"APPOINTMENT_WFM_PROVIDER": " StandIn "}, workforceConfig{provider: "standin"}, ""},
		"another provider is unknown":              {map[string]string{"APPOINTMENT_WFM_PROVIDER": "acme-wfm"}, workforceConfig{}, `"acme-wfm" is unknown`},
		"seeding the crew":                         {map[string]string{"APPOINTMENT_STANDIN_SEED_CREW": "true"}, workforceConfig{provider: "standin", seedCrew: true}, ""},
		"a bad seed flag":                          {map[string]string{"APPOINTMENT_STANDIN_SEED_CREW": "yes please"}, workforceConfig{}, "APPOINTMENT_STANDIN_SEED_CREW must be true or false"},
		"a timeout":                                {map[string]string{"APPOINTMENT_WFM_TIMEOUT": " 750ms "}, workforceConfig{provider: "standin", timeout: 750 * time.Millisecond}, ""},
		"a bad timeout":                            {map[string]string{"APPOINTMENT_WFM_TIMEOUT": "soon"}, workforceConfig{}, "invalid APPOINTMENT_WFM_TIMEOUT"},
		"a zero timeout":                           {map[string]string{"APPOINTMENT_WFM_TIMEOUT": "0s"}, workforceConfig{}, "invalid APPOINTMENT_WFM_TIMEOUT"},
		"a clock offset":                           {map[string]string{"APPOINTMENT_STANDIN_CLOCK_OFFSET": " 72h "}, workforceConfig{provider: "standin", clockOffset: 72 * time.Hour}, ""},
		"a bad clock offset":                       {map[string]string{"APPOINTMENT_STANDIN_CLOCK_OFFSET": "soon"}, workforceConfig{}, "must be a non-negative duration"},
		"a negative clock offset":                  {map[string]string{"APPOINTMENT_STANDIN_CLOCK_OFFSET": "-1h"}, workforceConfig{}, "must be a non-negative duration"},
		"staging is not production":                {map[string]string{"APP_ENV": "staging"}, workforceConfig{provider: "standin"}, ""},
		"production refuses the stand-in":          {map[string]string{"APP_ENV": "production"}, workforceConfig{}, "refused with APP_ENV=production"},
		"prod refuses it too":                      {map[string]string{"APP_ENV": " PROD "}, workforceConfig{}, "refused with APP_ENV=production"},
		"an explicit false still refuses":          {map[string]string{"APP_ENV": "production", "APPOINTMENT_WFM_ALLOW_STANDIN": "false"}, workforceConfig{}, "refused with APP_ENV=production"},
		"a bad allow flag in production":           {map[string]string{"APP_ENV": "production", "APPOINTMENT_WFM_ALLOW_STANDIN": "maybe"}, workforceConfig{}, "APPOINTMENT_WFM_ALLOW_STANDIN must be true or false"},
		"the override allows it":                   {map[string]string{"APP_ENV": "production", "APPOINTMENT_WFM_ALLOW_STANDIN": "true"}, workforceConfig{provider: "standin"}, ""},
		"the allow flag outside production":        {map[string]string{"APPOINTMENT_WFM_ALLOW_STANDIN": "maybe"}, workforceConfig{provider: "standin"}, ""},
		"the seed crew is refused in production even when allowed": {
			map[string]string{"APP_ENV": "production", "APPOINTMENT_WFM_ALLOW_STANDIN": "true", "APPOINTMENT_STANDIN_SEED_CREW": "true"},
			workforceConfig{}, "APPOINTMENT_STANDIN_SEED_CREW is refused with APP_ENV=production"},
		"the seed crew is refused with prod too": {
			map[string]string{"APP_ENV": "prod", "APPOINTMENT_WFM_ALLOW_STANDIN": "true", "APPOINTMENT_STANDIN_SEED_CREW": "true"},
			workforceConfig{}, "APPOINTMENT_STANDIN_SEED_CREW is refused with APP_ENV=production"},
		"a clock offset is refused in production even when allowed": {
			map[string]string{"APP_ENV": "production", "APPOINTMENT_WFM_ALLOW_STANDIN": "true", "APPOINTMENT_STANDIN_CLOCK_OFFSET": "1h"},
			workforceConfig{}, "APPOINTMENT_STANDIN_CLOCK_OFFSET is refused with APP_ENV=production"},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := readWorkforceConfig(envOf(tc.env), defaultProviders())
			if tc.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tc.wantErr)
				return
			}
			require.NoError(t, err)
			if tc.want.timeout == 0 {
				tc.want.timeout = usecase.DefaultWorkforceTimeout
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

// The erase's time for one cancel is derived from the timeout, so the timeout and a second of
// transaction must fit in the consumer's message timeout.
func TestReadWorkforceConfig_TheTimeoutMustFitTheMessageTimeout(t *testing.T) {
	got, err := readWorkforceConfig(envOf(map[string]string{"APPOINTMENT_WFM_TIMEOUT": "28s"}), defaultProviders())
	require.NoError(t, err)
	assert.Equal(t, 28*time.Second, got.timeout)

	for _, v := range []string{"29s", "30s", "2m"} {
		_, err = readWorkforceConfig(envOf(map[string]string{"APPOINTMENT_WFM_TIMEOUT": v}), defaultProviders())
		require.Error(t, err, v)
		assert.Contains(t, err.Error(), "message timeout")
	}
}

func TestReadWorkforceConfig_RunningTheStandInInProductionIsLoggedAsAWarning(t *testing.T) {
	var buf bytes.Buffer
	orig := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	defer slog.SetDefault(orig)

	_, err := readWorkforceConfig(envOf(map[string]string{"APP_ENV": "production", "APPOINTMENT_WFM_ALLOW_STANDIN": "true"}), defaultProviders())
	require.NoError(t, err)
	var line struct{ Level, Msg string }
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	assert.Equal(t, "WARN", line.Level)
	assert.Contains(t, line.Msg, "stand-in field workforce system in production")

	buf.Reset()
	_, err = readWorkforceConfig(envOf(nil), defaultProviders())
	require.NoError(t, err)
	assert.Empty(t, buf.String(), "no warning outside production")
}

// The choice of the adapter is checked before the database or the broker is touched.
func TestRun_ProductionRefusesTheStandInBeforeOpeningAnything(t *testing.T) {
	err := run(context.Background(), envOf(map[string]string{
		"DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable", "RABBITMQ_URL": brokerURL, "APP_ENV": "production"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "refused with APP_ENV=production")
	assert.NotContains(t, err.Error(), "connect")

	err = run(context.Background(), envOf(map[string]string{
		"DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable", "RABBITMQ_URL": brokerURL, "APPOINTMENT_WFM_PROVIDER": "acme"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "is unknown")
}

func TestRun_ProductionRefusesTheSeedCrewBeforeOpeningAnything(t *testing.T) {
	err := run(context.Background(), envOf(map[string]string{
		"DB_URL": "postgres://nobody:x@127.0.0.1:1/none?sslmode=disable", "RABBITMQ_URL": brokerURL, "APP_ENV": "production",
		"APPOINTMENT_WFM_ALLOW_STANDIN": "true", "APPOINTMENT_STANDIN_SEED_CREW": "true"}))
	require.Error(t, err)
	assert.Contains(t, err.Error(), "APPOINTMENT_STANDIN_SEED_CREW is refused")
	assert.NotContains(t, err.Error(), "connect")
}

func TestRun_TheOverrideStartsTheStandInInProduction(t *testing.T) {
	// Production takes an https issuer only (the test issuer is plain http, refused there); it is
	// not called until a token is presented, so an unreachable one still lets the service start.
	addr, stop, done, _ := startRunWith(t, map[string]string{
		"APP_ENV": "production", "APPOINTMENT_WFM_ALLOW_STANDIN": "true", "AUTH_ISSUER_URL": "https://issuer.invalid/"})
	code, body := callAs(t, http.MethodGet, "http://"+addr+"/readyz", "", map[string]string{"Authorization": ""})
	assert.Equal(t, http.StatusOK, code, body)
	code, body = callAs(t, http.MethodGet, "http://"+addr+"/tmf-api/workOrderManagement/v4/technician", "", map[string]string{"Authorization": ""})
	assert.Equal(t, http.StatusUnauthorized, code, body)
	stop()
	assert.NoError(t, <-done)
}

// Without the seed flag a new database has no crew, so no slot is offered and no booking is possible.
func TestRun_SeedsTheFixtureCrewOnlyWhenAskedAndOnlyIntoAnEmptyCrew(t *testing.T) {
	list := func(addr string) string {
		code, body := call(t, http.MethodGet, "http://"+addr+"/tmf-api/workOrderManagement/v4/technician", "")
		require.Equal(t, http.StatusOK, code, body)
		return body
	}
	t.Run("not asked: no technician, nothing to book", func(t *testing.T) {
		addr, stop, done, _ := startRunWith(t, nil)
		assert.JSONEq(t, `[]`, list(addr))
		start := nextTuesday10()
		code, body := call(t, http.MethodPost, "http://"+addr+appts, slotBody(start, ""))
		assert.Equal(t, http.StatusBadRequest, code, body)
		stop()
		assert.NoError(t, <-done)
	})
	t.Run("asked: the two technicians of the fixture", func(t *testing.T) {
		addr, stop, done, _ := startRunWith(t, map[string]string{"APPOINTMENT_STANDIN_SEED_CREW": "1"})
		body := list(addr)
		assert.Contains(t, body, "TECH-001")
		assert.Contains(t, body, "TECH-002")
		start := nextTuesday10()
		code, body := call(t, http.MethodPost, "http://"+addr+appts, slotBody(start, ""))
		assert.Equal(t, http.StatusCreated, code, body)
		stop()
		assert.NoError(t, <-done)
	})
}

func TestRun_ACrewThatExistsIsNotSeededOver(t *testing.T) {
	env := map[string]string{"DB_URL": newDatabase(t), "APPOINTMENT_STANDIN_SEED_CREW": "true"}

	addr, stop, done, _ := startRunWith(t, env)
	code, body := callAs(t, http.MethodPut, "http://"+addr+"/tmf-api/workOrderManagement/v4/technician/TECH-001",
		`{"name":"Renamed by the operator","shift":[],"coverageArea":["*"]}`, map[string]string{"Content-Type": "application/json"})
	require.Equal(t, http.StatusOK, code, body)
	stop()
	require.NoError(t, <-done)

	addr, stop, done, _ = startRunWith(t, env)
	code, body = call(t, http.MethodGet, "http://"+addr+"/tmf-api/workOrderManagement/v4/technician", "")
	require.Equal(t, http.StatusOK, code)
	assert.Contains(t, body, "Renamed by the operator", "a restart does not reset an edited crew")
	assert.Contains(t, body, "TECH-002")
	stop()
	require.NoError(t, <-done)
}

// scheduling is a ports.Scheduling whose crew methods are scripted.
type scheduling struct {
	ports.Scheduling
	list      []domain.Technician
	listErr   error
	created   []string
	createErr map[string]error
}

func (s *scheduling) ListTechnicians(context.Context) ([]domain.Technician, error) {
	return s.list, s.listErr
}

func (s *scheduling) CreateTechnician(_ context.Context, t domain.Technician) (*domain.Technician, error) {
	s.created = append(s.created, t.ID)
	return &t, s.createErr[t.ID]
}

func TestSeedCrew(t *testing.T) {
	ctx := context.Background()

	s := &scheduling{}
	require.NoError(t, seedCrew(ctx, s))
	assert.Equal(t, []string{"TECH-001", "TECH-002"}, s.created)

	s = &scheduling{list: []domain.Technician{{ID: "OTHER"}}}
	require.NoError(t, seedCrew(ctx, s))
	assert.Empty(t, s.created, "an existing crew is left alone")

	s = &scheduling{createErr: map[string]error{"TECH-001": domain.ErrAlreadyExists}}
	require.NoError(t, seedCrew(ctx, s), "a technician another replica just created is fine")
	assert.Len(t, s.created, 2)

	s = &scheduling{listErr: errors.New("db down")}
	assert.ErrorContains(t, seedCrew(ctx, s), "failed to read the crew")

	s = &scheduling{createErr: map[string]error{"TECH-002": errors.New("db down")}}
	assert.ErrorContains(t, seedCrew(ctx, s), "failed to seed technician TECH-002")
}

func TestRun_TheClockOffsetMovesTheSlotsOffered(t *testing.T) {
	addr, stop, done, _ := startRunWith(t, map[string]string{
		"APPOINTMENT_STANDIN_SEED_CREW": "true", "APPOINTMENT_STANDIN_CLOCK_OFFSET": "240h"})
	code, body := call(t, http.MethodPost, "http://"+addr+search, `{"requestedTimeSlot":[{}]}`)
	require.Equal(t, http.StatusCreated, code, body)
	var slots struct {
		AvailableTimeSlot []struct {
			ValidFor struct{ StartDateTime time.Time }
		}
	}
	require.NoError(t, json.Unmarshal([]byte(body), &slots))
	require.NotEmpty(t, slots.AvailableTimeSlot, body)
	assert.True(t, slots.AvailableTimeSlot[0].ValidFor.StartDateTime.After(time.Now().Add(240*time.Hour)),
		"the first slot lies after the shifted now: %s", slots.AvailableTimeSlot[0].ValidFor.StartDateTime)
	stop()
	assert.NoError(t, <-done)
}

func TestRun_FailsWhenTheCrewCannotBeSeeded(t *testing.T) {
	useFakePublisher(t)
	orig := seedFixtureCrew
	seedFixtureCrew = func(context.Context, ports.Scheduling) error { return errors.New("seed refused") }
	defer func() { seedFixtureCrew = orig }()

	err := run(context.Background(), envOf(map[string]string{
		"DB_URL": newDatabase(t), "RABBITMQ_URL": brokerURL, "APPOINTMENT_STANDIN_SEED_CREW": "true"}))
	assert.ErrorContains(t, err, "seed refused")
}

// providersWith is the default table plus name, a provider whose crew is the service's own table
// but which is not the stand-in (no local crew), as a real WFM adapter's would be.
func providersWith(name string) providerTable {
	p := defaultProviders()
	p[name] = func(repo *repository.Repo) (ports.Workforce, bool) { return standin.New(repo), false }
	return p
}

func TestWorkforceOptions_LocalCrewOnlyForTheStandIn(t *testing.T) {
	standInOpts := workforceOptions(true, time.Second)
	otherOpts := workforceOptions(false, time.Second)
	assert.Len(t, standInOpts, len(otherOpts)+1, "the stand-in adds WithLocalCrew")

	_, localCrew := defaultProviders()[wfmStandIn](nil)
	assert.True(t, localCrew)
	_, localCrew = providersWith("acme")["acme"](nil)
	assert.False(t, localCrew)
}

func TestReadWorkforceConfig_ARegisteredProviderIsAcceptedWithoutTheStandInSettings(t *testing.T) {
	providers := providersWith("acme")
	cfg, err := readWorkforceConfig(envOf(map[string]string{"APPOINTMENT_WFM_PROVIDER": "Acme", "APP_ENV": "production"}), providers)
	require.NoError(t, err)
	assert.Equal(t, "acme", cfg.provider)

	for _, env := range []map[string]string{{"APPOINTMENT_STANDIN_SEED_CREW": "true"}, {"APPOINTMENT_STANDIN_CLOCK_OFFSET": "1h"}} {
		env["APPOINTMENT_WFM_PROVIDER"] = "acme"
		_, err = readWorkforceConfig(envOf(env), providers)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "for the stand-in only")
	}

	_, err = readWorkforceConfig(envOf(map[string]string{"APPOINTMENT_WFM_PROVIDER": "nope"}), providers)
	require.Error(t, err)
	assert.Contains(t, err.Error(), `the providers are "acme", "standin"`)
}

// With a provider that is not the stand-in the crew is the workforce system's: the technician
// admin API reads it but answers 501 notSupported to a write, while the stand-in's writes it.
func TestRun_TheTechnicianAdminAPIAnswers501WithARealAdapter(t *testing.T) {
	addr, stop, done, _ := startRunProviders(t, map[string]string{"APPOINTMENT_WFM_PROVIDER": "acme"}, providersWith("acme"))
	base := "http://" + addr + "/tmf-api/workOrderManagement/v4/technician"
	hdr := map[string]string{"Content-Type": "application/json"}
	tech := `{"id":"TECH-9","name":"Nine","shift":[],"coverageArea":["*"]}`

	code, body := callAs(t, http.MethodPost, base, tech, hdr)
	assert.Equal(t, http.StatusNotImplemented, code, body)
	assert.Contains(t, body, "notSupported")
	code, body = callAs(t, http.MethodPut, base+"/TECH-9", tech, hdr)
	assert.Equal(t, http.StatusNotImplemented, code, body)
	assert.Contains(t, body, "notSupported")
	code, body = call(t, http.MethodGet, base, "")
	assert.Equal(t, http.StatusOK, code, body)
	stop()
	assert.NoError(t, <-done)

	// The stand-in (the default) writes the crew.
	addr, stop, done, _ = startRunWith(t, nil)
	code, body = callAs(t, http.MethodPost, "http://"+addr+"/tmf-api/workOrderManagement/v4/technician", tech, hdr)
	assert.Equal(t, http.StatusCreated, code, body)
	stop()
	assert.NoError(t, <-done)
}
