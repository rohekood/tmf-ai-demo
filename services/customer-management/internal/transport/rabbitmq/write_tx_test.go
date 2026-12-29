package rabbitmq

import (
	"context"
	"testing"

	"tmf/services/customer-management/internal/domain"

	amqp "github.com/rabbitmq/amqp091-go"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// GAP-016: the repository refuses a write outside TransactionManager.RunInTransaction (the audit
// user is set there), so every handler that writes must open one. The party events and the
// interaction log were the handlers that wrote on the bare context.

type inTxKey struct{}

// markingTM marks the context it hands to fn, standing for the transaction a real manager opens.
type markingTM struct{ runs int }

func (m *markingTM) RunInTransaction(ctx context.Context, fn func(ctx context.Context) error) error {
	m.runs++
	return fn(context.WithValue(ctx, inTxKey{}, true))
}

// writesInTx makes the mocked write record whether it ran with a marked context.
func writesInTx(repo *MockRepository, method string, args ...any) *[]bool {
	var seen []bool
	repo.On(method, args...).Run(func(a mock.Arguments) {
		seen = append(seen, a.Get(0).(context.Context).Value(inTxKey{}) == true)
	}).Return(nil)
	return &seen
}

func TestHandlers_WriteInsideATransaction(t *testing.T) {
	newHandlers := func() (*Handlers, *MockRepository, *markingTM) {
		repo, tm := new(MockRepository), &markingTM{}
		return NewHandlers(repo, new(MockPublisher), tm, new(mockEventPublisher)), repo, tm
	}
	ctx := context.Background()

	t.Run("log interaction", func(t *testing.T) {
		h, repo, tm := newHandlers()
		seen := writesInTx(repo, "AddInteraction", mock.Anything, mock.Anything)
		require.NoError(t, h.HandleLogInteraction(ctx, amqp.Delivery{Body: []byte(`{"customerId":"c-1"}`)}))
		assert.Equal(t, []bool{true}, *seen)
		assert.Equal(t, 1, tm.runs)
	})

	t.Run("party updated patches each linked customer in its own transaction", func(t *testing.T) {
		h, repo, tm := newHandlers()
		repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{{ID: "c-1", Name: "Old"}, {ID: "c-2", Name: "Old"}}, nil)
		seen := writesInTx(repo, "PatchCustomer", mock.Anything, mock.Anything, mock.Anything)
		require.NoError(t, h.HandlePartyEvent(ctx, amqp.Delivery{RoutingKey: EvtPartyUpdated, Body: []byte(`{"id":"p-1","@type":"Organization","tradingName":"New"}`)}))
		assert.Equal(t, []bool{true, true}, *seen)
		assert.Equal(t, 2, tm.runs)
	})

	t.Run("party deleted erases each linked customer through the eraser, not by a bare write", func(t *testing.T) {
		h, repo, _ := newHandlers()
		eraser := new(mockEraser)
		h.WithEraser(eraser)
		repo.On("SearchCustomers", mock.Anything, mock.Anything).Return([]domain.Customer{{ID: "c-1"}, {ID: "c-2"}}, nil)
		eraser.On("Record", mock.Anything, mock.Anything, mock.Anything).Return("r", nil)
		eraser.On("Process", mock.Anything, "r").Return(nil)
		require.NoError(t, h.HandlePartyEvent(ctx, amqp.Delivery{RoutingKey: EvtPartyDeleted, Body: []byte(`{"id":"p-1"}`)}))
		eraser.AssertNumberOfCalls(t, "Record", 2)
		repo.AssertNotCalled(t, "PatchCustomer", mock.Anything, mock.Anything, mock.Anything)
	})
}
