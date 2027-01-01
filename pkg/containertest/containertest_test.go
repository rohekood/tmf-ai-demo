package containertest_test

import (
	"context"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/testcontainers/testcontainers-go"

	"tmf/pkg/containertest"
)

// fake is a container that records when it is terminated.
type fake struct {
	name  string
	err   error
	log   *[]string
	calls int
}

func (f *fake) Terminate(context.Context, ...testcontainers.TerminateOption) error {
	f.calls++
	*f.log = append(*f.log, f.name)
	return f.err
}

func TestRunTerminatesOnPass(t *testing.T) {
	var log []string
	c := &fake{name: "pg", log: &log}
	code := containertest.Run(containertest.RunnerFunc(func() int { return 0 }), func(_ context.Context, s *containertest.Session) error {
		s.Track(c)
		return nil
	})
	assert.Equal(t, 0, code)
	assert.Equal(t, 1, c.calls)
}

func TestRunTerminatesOnFailingTests(t *testing.T) {
	var log []string
	c := &fake{name: "pg", log: &log}
	code := containertest.Run(containertest.RunnerFunc(func() int { return 1 }), func(_ context.Context, s *containertest.Session) error {
		s.Track(c)
		return nil
	})
	assert.Equal(t, 1, code)
	assert.Equal(t, 1, c.calls)
}

func TestRunTerminatesOnPanicAndKeepsPanicking(t *testing.T) {
	var log []string
	c := &fake{name: "pg", log: &log}
	assert.PanicsWithValue(t, "boom", func() {
		containertest.Run(containertest.RunnerFunc(func() int { panic("boom") }), func(_ context.Context, s *containertest.Session) error {
			s.Track(c)
			return nil
		})
	})
	assert.Equal(t, 1, c.calls, "the container must be terminated before the panic leaves Run")
}

func TestRunTerminatesWhatSetupStartedWhenSetupFails(t *testing.T) {
	var log []string
	c := &fake{name: "pg", log: &log}
	ran := false
	code := containertest.Run(containertest.RunnerFunc(func() int { ran = true; return 0 }), func(_ context.Context, s *containertest.Session) error {
		s.Track(c)
		return errors.New("second container failed")
	})
	assert.Equal(t, 1, code)
	assert.False(t, ran, "no test runs after a failed setup")
	assert.Equal(t, 1, c.calls)
}

func TestRunLogsCleanupFailure(t *testing.T) {
	var log []string
	c := &fake{name: "pg", log: &log, err: errors.New("runtime gone")}
	code := containertest.Run(containertest.RunnerFunc(func() int { return 0 }), func(_ context.Context, s *containertest.Session) error {
		s.Track(c)
		return nil
	})
	assert.Equal(t, 0, code, "a cleanup failure is logged, it does not change the test result")
	assert.Equal(t, 1, c.calls)
}

func TestCleanupTerminatesNewestFirstReportsEveryFailureAndIsIdempotent(t *testing.T) {
	var log []string
	a := &fake{name: "a", log: &log, err: errors.New("a failed")}
	b := &fake{name: "b", log: &log}
	c := &fake{name: "c", log: &log, err: errors.New("c failed")}
	s := &containertest.Session{}
	for _, f := range []*fake{a, b, c} {
		s.Track(f)
	}
	err := s.Cleanup(context.Background())
	require.Error(t, err)
	assert.Equal(t, []string{"c", "b", "a"}, log)
	assert.ErrorContains(t, err, "a failed")
	assert.ErrorContains(t, err, "c failed")

	require.NoError(t, s.Cleanup(context.Background()))
	assert.Len(t, log, 3, "a second Cleanup terminates nothing again")
}

// recorder is a testing.TB whose cleanups run when the test decides, so the paths a real test can
// not take (a failing or panicking test) are still driven.
type recorder struct {
	testing.TB
	cleanups []func()
	errors   []string
}

func (r *recorder) Helper()          {}
func (r *recorder) Cleanup(f func()) { r.cleanups = append(r.cleanups, f) }
func (r *recorder) Errorf(format string, _ ...any) {
	r.errors = append(r.errors, format)
}

func (r *recorder) finish() {
	for i := len(r.cleanups) - 1; i >= 0; i-- {
		r.cleanups[i]()
	}
}

func TestCleanupOnRunsWhenTheTestEnds(t *testing.T) {
	t.Run("passing test", func(t *testing.T) {
		var log []string
		c := &fake{name: "pg", log: &log}
		t.Run("inner", func(t *testing.T) { containertest.CleanupOn(t, c) })
		assert.Equal(t, 1, c.calls, "terminated when the inner test returned")
	})
	t.Run("failing test", func(t *testing.T) {
		var log []string
		c := &fake{name: "pg", log: &log}
		r := &recorder{TB: t}
		containertest.CleanupOn(r, c)
		// A failed test (t.Fatal, FailNow) still runs its cleanups; the recorder runs them the same way.
		r.finish()
		assert.Equal(t, 1, c.calls)
		assert.Empty(t, r.errors)
	})
	t.Run("panicking test", func(t *testing.T) {
		var log []string
		c := &fake{name: "pg", log: &log}
		r := &recorder{TB: t}
		containertest.CleanupOn(r, c)
		assert.Panics(t, func() {
			defer r.finish() // the testing package runs cleanups while a panic unwinds
			panic("boom")
		})
		assert.Equal(t, 1, c.calls)
	})
	t.Run("terminate failure fails the test", func(t *testing.T) {
		var log []string
		c := &fake{name: "pg", log: &log, err: errors.New("gone")}
		r := &recorder{TB: t}
		containertest.CleanupOn(r, c)
		r.finish()
		assert.Len(t, r.errors, 1)
	})
}

func TestRunIDHonoursEnvironmentAndIsStable(t *testing.T) {
	first := containertest.RunID()
	assert.NotEmpty(t, first)
	assert.Equal(t, first, containertest.RunID())
	if want := os.Getenv(containertest.RunIDEnv); want != "" {
		assert.Equal(t, want, first)
	}
}
