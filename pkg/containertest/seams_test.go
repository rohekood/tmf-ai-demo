package containertest

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"
)

// fakePG and fakeMQ stand in for real containers, so every branch of the helpers runs without a
// container runtime.
type fakePG struct {
	terminated int
	urlErr     error
}

func (f *fakePG) Terminate(context.Context, ...testcontainers.TerminateOption) error {
	f.terminated++
	return nil
}

func (f *fakePG) ConnectionString(_ context.Context, args ...string) (string, error) {
	return "postgres://x/app?" + args[0], f.urlErr
}

type fakeMQ struct {
	terminated       int
	amqpErr, mgmtErr error
}

func (f *fakeMQ) Terminate(context.Context, ...testcontainers.TerminateOption) error {
	f.terminated++
	return nil
}
func (f *fakeMQ) AmqpURL(context.Context) (string, error) { return "amqp://x", f.amqpErr }
func (f *fakeMQ) HttpURL(context.Context) (string, error) { return "http://x", f.mgmtErr }

// fatalTB is a testing.TB whose Fatal and Fatalf panic, and whose cleanups run on finish.
type fatalTB struct {
	testing.TB
	cleanups []func()
}

type fatal struct{}

func (r *fatalTB) Helper()               {}
func (r *fatalTB) Cleanup(f func())      { r.cleanups = append(r.cleanups, f) }
func (r *fatalTB) Fatal(...any)          { panic(fatal{}) }
func (r *fatalTB) Fatalf(string, ...any) { panic(fatal{}) }
func (r *fatalTB) finish() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
}

func seam(t *testing.T, pg pgContainer, pgErr error, mq mqContainer, mqErr error) {
	t.Helper()
	origPG, origMQ := startPostgres, startRabbitMQ
	t.Cleanup(func() { startPostgres, startRabbitMQ = origPG, origMQ })
	startPostgres = func(context.Context, string, string, string, []testcontainers.ContainerCustomizer) (pgContainer, error) {
		return pg, pgErr
	}
	startRabbitMQ = func(context.Context) (mqContainer, error) { return mq, mqErr }
}

func TestSessionPostgres(t *testing.T) {
	ctx := context.Background()
	pg := &fakePG{}
	seam(t, pg, nil, nil, nil)
	s := &Session{}
	url, err := s.Postgres(ctx, "app", "app", "secret")
	require.NoError(t, err)
	assert.Equal(t, "postgres://x/app?sslmode=disable", url)
	require.NoError(t, s.Cleanup(ctx))
	assert.Equal(t, 1, pg.terminated)
}

func TestSessionPostgresTracksAContainerThatFailedToStart(t *testing.T) {
	ctx := context.Background()
	pg := &fakePG{}
	seam(t, pg, errors.New("not ready"), nil, nil)
	s := &Session{}
	_, err := s.Postgres(ctx, "app", "app", "secret")
	assert.ErrorContains(t, err, "start postgres: not ready")
	require.NoError(t, s.Cleanup(ctx))
	assert.Equal(t, 1, pg.terminated, "a started-but-unready container is still terminated")
}

func TestSessionPostgresWithNothingStartedTracksNothing(t *testing.T) {
	seam(t, nil, errors.New("no runtime"), nil, nil)
	s := &Session{}
	_, err := s.Postgres(context.Background(), "app", "app", "secret")
	assert.Error(t, err)
	assert.Empty(t, s.tracked)
}

func TestSessionPostgresURLFailureKeepsContainerTracked(t *testing.T) {
	ctx := context.Background()
	pg := &fakePG{urlErr: errors.New("no port")}
	seam(t, pg, nil, nil, nil)
	s := &Session{}
	_, err := s.Postgres(ctx, "app", "app", "secret")
	assert.ErrorContains(t, err, "postgres connection string")
	require.NoError(t, s.Cleanup(ctx))
	assert.Equal(t, 1, pg.terminated)
}

func TestSessionRabbitMQ(t *testing.T) {
	ctx := context.Background()
	mq := &fakeMQ{}
	seam(t, nil, nil, mq, nil)
	s := &Session{}
	amqpURL, mgmtURL, err := s.RabbitMQ(ctx)
	require.NoError(t, err)
	assert.Equal(t, "amqp://x", amqpURL)
	assert.Equal(t, "http://x", mgmtURL)
	require.NoError(t, s.Cleanup(ctx))
	assert.Equal(t, 1, mq.terminated)
}

func TestSessionRabbitMQFailures(t *testing.T) {
	ctx := context.Background()
	for name, tc := range map[string]struct {
		mq      *fakeMQ
		startEr error
		want    string
	}{
		"start":    {mq: &fakeMQ{}, startEr: errors.New("x"), want: "start rabbitmq"},
		"amqp url": {mq: &fakeMQ{amqpErr: errors.New("x")}, want: "rabbitmq amqp url"},
		"mgmt url": {mq: &fakeMQ{mgmtErr: errors.New("x")}, want: "rabbitmq management url"},
	} {
		t.Run(name, func(t *testing.T) {
			seam(t, nil, nil, tc.mq, tc.startEr)
			s := &Session{}
			_, _, err := s.RabbitMQ(ctx)
			assert.ErrorContains(t, err, tc.want)
			require.NoError(t, s.Cleanup(ctx))
			assert.Equal(t, 1, tc.mq.terminated)
		})
	}
	seam(t, nil, nil, nil, errors.New("no runtime"))
	s := &Session{}
	_, _, err := s.RabbitMQ(ctx)
	assert.Error(t, err)
	assert.Empty(t, s.tracked)
}

func TestPostgresT(t *testing.T) {
	pg := &fakePG{}
	seam(t, pg, nil, nil, nil)
	r := &fatalTB{TB: t}
	assert.Equal(t, "postgres://x/app?sslmode=disable", PostgresT(r, "app", "app", "secret"))
	assert.Zero(t, pg.terminated)
	r.finish()
	assert.Equal(t, 1, pg.terminated)
}

func TestPostgresTFailsTheTestButStillTerminates(t *testing.T) {
	pg := &fakePG{}
	seam(t, pg, errors.New("not ready"), nil, nil)
	r := &fatalTB{TB: t}
	assert.Panics(t, func() { PostgresT(r, "app", "app", "secret") })
	r.finish()
	assert.Equal(t, 1, pg.terminated)

	pg = &fakePG{urlErr: errors.New("no port")}
	seam(t, pg, nil, nil, nil)
	r = &fatalTB{TB: t}
	assert.Panics(t, func() { PostgresT(r, "app", "app", "secret") })
	r.finish()
	assert.Equal(t, 1, pg.terminated)

	seam(t, nil, errors.New("no runtime"), nil, nil)
	r = &fatalTB{TB: t}
	assert.Panics(t, func() { PostgresT(r, "app", "app", "secret") })
	assert.Empty(t, r.cleanups)
}

func TestRabbitMQT(t *testing.T) {
	mq := &fakeMQ{}
	seam(t, nil, nil, mq, nil)
	r := &fatalTB{TB: t}
	amqpURL, mgmtURL := RabbitMQT(r)
	assert.Equal(t, "amqp://x", amqpURL)
	assert.Equal(t, "http://x", mgmtURL)
	r.finish()
	assert.Equal(t, 1, mq.terminated)
}

func TestRabbitMQTFailsTheTestButStillTerminates(t *testing.T) {
	mq := &fakeMQ{}
	seam(t, nil, nil, mq, errors.New("not ready"))
	r := &fatalTB{TB: t}
	assert.Panics(t, func() { RabbitMQT(r) })
	r.finish()
	assert.Equal(t, 1, mq.terminated)

	mq = &fakeMQ{amqpErr: errors.New("x")}
	seam(t, nil, nil, mq, nil)
	r = &fatalTB{TB: t}
	assert.Panics(t, func() { RabbitMQT(r) })
	r.finish()
	assert.Equal(t, 1, mq.terminated)

	seam(t, nil, nil, nil, errors.New("no runtime"))
	r = &fatalTB{TB: t}
	assert.Panics(t, func() { RabbitMQT(r) })
	assert.Empty(t, r.cleanups)
}
