package publisher_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"

	"tmf/pkg/erasure"
	"tmf/pkg/rabbitmq"
	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/adapter/repository"
	"tmf/services/service-ordering/internal/core/domain"
	"tmf/services/service-ordering/internal/usecase"
)

func erasingFlow(t *testing.T) (flow, *repository.ErasureRepo) {
	t.Helper()
	keys, err := erasure.LoadConsumerKeys(func(k string) string {
		if k == erasure.EnvAppEnv {
			return "test"
		}
		return ""
	})
	require.NoError(t, err)
	db := newDB(t)
	er := repository.NewErasureRepo(db, keys, time.Hour)
	uc := usecase.New(repository.NewRepo(db), repository.NewTransactionManager(db), publisher.NewOutboxPublisher(),
		usecase.WithClock(func() time.Time { return now }), usecase.WithErasureGuard(er))
	return flow{db: db, uc: uc}, er
}

// The order of an erased customer, created late or moved on later by a message whose user is the
// customer, relays no user: the header would name the customer in the published event.
func TestTheEventsOfAnErasedCustomersOrderCarryNoUser(t *testing.T) {
	f, er := erasingFlow(t)
	ctx := context.WithValue(userCtx(), rabbitmq.ContextKeyUserID, "cust-1")
	require.NoError(t, repository.NewTransactionManager(f.db).Run(ctx, func(ctx context.Context) error { return er.RecordErased(ctx, "cust-1") }))

	late, _, err := f.uc.CreateOrder(ctx, request("po-late"))
	require.NoError(t, err)
	assert.True(t, late.IsAnonymised())
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{Order: domain.OrderRef{ID: late.ID}, To: domain.StateInProgress})
	require.NoError(t, err)
	live, _, err := f.uc.CreateOrder(ctx, func() domain.OrderRequest { r := request("po-live"); r.CustomerID = "cust-2"; return r }())
	require.NoError(t, err)
	_, err = f.uc.Transition(ctx, domain.TransitionRequest{Order: domain.OrderRef{ID: live.ID}, To: domain.StateInProgress})
	require.NoError(t, err)

	byOrder := map[string][]string{}
	for _, row := range f.outbox(t) {
		var p struct {
			ServiceOrder struct {
				ID string `json:"id"`
			} `json:"serviceOrder"`
		}
		require.NoError(t, json.Unmarshal(row.Payload, &p))
		byOrder[p.ServiceOrder.ID] = append(byOrder[p.ServiceOrder.ID], string(row.Headers))
	}
	require.Len(t, byOrder[late.ID], 2)
	for _, h := range byOrder[late.ID] {
		assert.JSONEq(t, `{"X-Correlation-ID":"corr-1"}`, h)
	}
	for _, h := range byOrder[live.ID] {
		assert.JSONEq(t, `{"X-User-ID":"cust-1","X-Correlation-ID":"corr-1"}`, h)
	}
}

func TestSaveFailingToReadTheActingUserFailsTheWrite(t *testing.T) {
	f := newFlow(t)
	boom := errors.New("injected")
	require.NoError(t, f.db.Callback().Row().Before("gorm:row").Register("fail-current-setting", func(tx *gorm.DB) {
		if strings.Contains(tx.Statement.SQL.String(), "current_setting") {
			_ = tx.AddError(boom)
		}
	}))
	_, _, err := f.uc.CreateOrder(userCtx(), request("po-1"))
	assert.ErrorIs(t, err, boom)
}
