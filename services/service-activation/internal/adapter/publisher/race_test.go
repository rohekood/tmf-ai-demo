package publisher_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-activation/internal/adapter/publisher"
	"tmf/services/service-activation/internal/adapter/repository"
	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
	"tmf/services/service-activation/internal/usecase"
)

// gatedTester is the post-activation test, held until a test releases it, so one replica can be
// stopped between "configured and tested" and "recorded" while another overtakes it.
type gatedTester struct {
	entered chan string
	release map[string]chan struct{}
	result  map[string]ports.TestResult
}

func (g *gatedTester) Test(_ context.Context, _ domain.ActivationRequest, ref string) (ports.TestResult, error) {
	g.entered <- ref
	<-g.release[ref]
	return g.result[ref], nil
}

// fixedNet answers every Apply with its own reference: each replica has a network handle of its own.
type fixedNet struct{ ref string }

func (n fixedNet) Apply(context.Context, domain.ActivationRequest) (string, error) { return n.ref, nil }
func (n fixedNet) Rollback(context.Context, string) error                          { return nil }

func request() domain.ActivationRequest {
	return domain.ActivationRequest{ExternalID: "so-1:1.1", ServiceOrderID: "so-1", ItemID: "1.1", SpecificationID: "RFS_GPON"}
}

// Two replicas handle the same command at once (a redelivery while the first delivery is still
// running): both configure and test, but exactly one result is recorded and announced, whichever
// records first, and the other finds it recorded under the row lock and announces nothing.
// The first replica is held after its test, inside the use case, until the second has finished.
func TestRace_TwoReplicasOfTheSameCommandAnnounceOneResult(t *testing.T) {
	db := newDB(t)
	tester := &gatedTester{
		entered: make(chan string, 2),
		release: map[string]chan struct{}{"ref-1": make(chan struct{}), "ref-2": make(chan struct{})},
		// The two replicas would disagree (a flapping line): the first to record decides.
		result: map[string]ports.TestResult{"ref-1": {Passed: false, Detail: "flapped"}, "ref-2": {Passed: true, Detail: "ok"}},
	}
	newUC := func(ref string) *usecase.Service {
		return usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(), fixedNet{ref}, tester)
	}
	first, second := newUC("ref-1"), newUC("ref-2")

	type outcome struct {
		a   domain.Activation
		err error
	}
	firstDone := make(chan outcome, 1)
	go func() {
		a, err := first.Activate(context.Background(), request())
		firstDone <- outcome{a, err}
	}()
	require.Equal(t, "ref-1", <-tester.entered, "the first replica is inside its test")

	secondDone := make(chan outcome, 1)
	go func() {
		a, err := second.Activate(context.Background(), request())
		secondDone <- outcome{a, err}
	}()
	require.Equal(t, "ref-2", <-tester.entered, "the second replica found the requested activation and is inside its test too")

	close(tester.release["ref-2"])
	got2 := <-secondDone
	require.NoError(t, got2.err)
	assert.Equal(t, domain.StateCompleted, got2.a.State, "the second replica recorded first")

	close(tester.release["ref-1"])
	select {
	case got1 := <-firstDone:
		require.NoError(t, got1.err)
		assert.Equal(t, domain.StateCompleted, got1.a.State, "the first replica returns the recorded result, not its own failed one")
		assert.Equal(t, "ref-2", got1.a.ConfigurationRef)
	case <-time.After(30 * time.Second):
		t.Fatal("the first replica did not finish")
	}

	var events []repository.OutboxEventModel
	require.NoError(t, db.Find(&events).Error)
	require.Len(t, events, 1, "one result event")
	assert.Equal(t, domain.EvtServiceActivationCompleted, events[0].RoutingKey)
	var activations int64
	require.NoError(t, db.Model(&repository.ActivationModel{}).Count(&activations).Error)
	assert.EqualValues(t, 1, activations, "one activation per external id")
}
