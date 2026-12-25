package handler_test

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/resource-allocation/internal/adapter/handler"
	"tmf/services/resource-allocation/internal/core/domain"
)

const sagaID = "5b1b8e7c-1d0e-4c58-9d3e-0a6f2b9c1a11"

type capacityStub struct {
	verdict domain.CapacityVerdict
	err     error
	calls   int
}

func (c *capacityStub) CheckCapacity(context.Context) (domain.CapacityVerdict, error) {
	c.calls++
	return c.verdict, c.err
}

type sent struct {
	exchange, key string
	body          map[string]any
}

type replierStub struct {
	got []sent
	err error
}

func (r *replierStub) Publish(_ context.Context, exchange, key string, body any) error {
	raw, _ := json.Marshal(body)
	var m map[string]any
	_ = json.Unmarshal(raw, &m)
	r.got = append(r.got, sent{exchange, key, m})
	return r.err
}

func cmd(id string) []byte { return []byte(`{"sagaId":"` + id + `","items":[{"id":"i1"}]}`) }

func TestHandleReserve_GrantedAnswersReservedWithTheSagaID(t *testing.T) {
	cap, rep := &capacityStub{}, &replierStub{}

	err := handler.NewCheckout(cap, rep).HandleReserve(context.Background(), cmd(sagaID))

	require.NoError(t, err)
	assert.Equal(t, []sent{{"ex.domain.order", "evt.inventory.resource.reserved", map[string]any{"orderId": sagaID}}}, rep.got)
}

func TestHandleReserve_RefusedAnswersFailedWithTheShortPools(t *testing.T) {
	cap := &capacityStub{verdict: domain.CapacityVerdict{Short: []string{"RS_PORT", "RS_ONT"}}}
	rep := &replierStub{}

	err := handler.NewCheckout(cap, rep).HandleReserve(context.Background(), cmd(sagaID))

	require.NoError(t, err, "a refusal is an answer, not a failure of the command")
	assert.Equal(t, []sent{{"ex.domain.order", "evt.inventory.resource.failed", map[string]any{
		"orderId": sagaID, "reason": "InsufficientCapacity", "resourceSpecifications": []any{"RS_PORT", "RS_ONT"},
	}}}, rep.got)
}

// A redelivery of the command is answered again with the same verdict (the check is stateless and
// the saga ignores an answer it no longer waits for): nothing accumulates.
func TestHandleReserve_RedeliveryAnswersTheSameAgain(t *testing.T) {
	cap, rep := &capacityStub{}, &replierStub{}
	h := handler.NewCheckout(cap, rep)

	require.NoError(t, h.HandleReserve(context.Background(), cmd(sagaID)))
	require.NoError(t, h.HandleReserve(context.Background(), cmd(sagaID)))

	require.Len(t, rep.got, 2)
	assert.Equal(t, rep.got[0], rep.got[1])
}

func TestHandleReserve_FailuresAreReturnedForARetry(t *testing.T) {
	boom := errors.New("boom")
	t.Run("the pools cannot be read", func(t *testing.T) {
		rep := &replierStub{}
		err := handler.NewCheckout(&capacityStub{err: boom}, rep).HandleReserve(context.Background(), cmd(sagaID))
		assert.ErrorIs(t, err, boom)
		assert.False(t, rabbitmq.IsPermanent(err))
		assert.Empty(t, rep.got, "no answer is guessed")
	})
	t.Run("the grant cannot be published", func(t *testing.T) {
		err := handler.NewCheckout(&capacityStub{}, &replierStub{err: boom}).HandleReserve(context.Background(), cmd(sagaID))
		assert.ErrorIs(t, err, boom)
		assert.False(t, rabbitmq.IsPermanent(err))
	})
	t.Run("the refusal cannot be published", func(t *testing.T) {
		cap := &capacityStub{verdict: domain.CapacityVerdict{Short: []string{"RS_VLAN"}}}
		err := handler.NewCheckout(cap, &replierStub{err: boom}).HandleReserve(context.Background(), cmd(sagaID))
		assert.ErrorIs(t, err, boom)
	})
}

func TestHandleRelease_IsConfirmedAndIdempotent(t *testing.T) {
	cap, rep := &capacityStub{}, &replierStub{}
	h := handler.NewCheckout(cap, rep)

	require.NoError(t, h.HandleRelease(context.Background(), []byte(`{"sagaId":"`+sagaID+`","reason":"PaymentDeclined"}`)))
	require.NoError(t, h.HandleRelease(context.Background(), []byte(`{"sagaId":"`+sagaID+`","reason":"CompensationRetry"}`)))

	want := sent{"ex.domain.order", "evt.inventory.resource.released", map[string]any{"sagaId": sagaID}}
	assert.Equal(t, []sent{want, want}, rep.got, "every release is confirmed, a repeat included")
	assert.Zero(t, cap.calls, "a release reads no pool")
}

func TestHandleRelease_ConfirmationFailureIsReturnedForARetry(t *testing.T) {
	boom := errors.New("boom")

	err := handler.NewCheckout(&capacityStub{}, &replierStub{err: boom}).HandleRelease(context.Background(), cmd(sagaID))

	assert.ErrorIs(t, err, boom)
}

func TestCheckoutCommands_UnanswerableOnesAreDeadLettered(t *testing.T) {
	for name, payload := range map[string]string{
		"not json":      `{`,
		"no saga id":    `{"items":[]}`,
		"not a uuid":    `{"sagaId":"saga-1"}`,
		"a number":      `{"sagaId":7}`,
		"an empty uuid": `{"sagaId":""}`,
	} {
		for cmdName, call := range map[string]func(*handler.Checkout, []byte) error{
			"reserve": func(h *handler.Checkout, p []byte) error { return h.HandleReserve(context.Background(), p) },
			"release": func(h *handler.Checkout, p []byte) error { return h.HandleRelease(context.Background(), p) },
		} {
			t.Run(cmdName+" "+name, func(t *testing.T) {
				cap, rep := &capacityStub{}, &replierStub{}

				err := call(handler.NewCheckout(cap, rep), []byte(payload))

				require.Error(t, err)
				assert.True(t, rabbitmq.IsPermanent(err))
				assert.Empty(t, rep.got)
				assert.Zero(t, cap.calls)
			})
		}
	}
}

// The three answers carry exactly the payload fields docs/interfaces/inventory.json documents for
// them, and the reserve and release commands are documented as answered by this service.
func TestCheckoutAnswersMatchTheInventoryContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "inventory.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string         `json:"description"`
		Payload     map[string]any `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))
	keys := func(m map[string]any) []string {
		var out []string
		for k := range m {
			out = append(out, k)
		}
		sort.Strings(out)
		return out
	}

	granted, refused, released := &replierStub{}, &replierStub{}, &replierStub{}
	require.NoError(t, handler.NewCheckout(&capacityStub{}, granted).HandleReserve(context.Background(), cmd(sagaID)))
	require.NoError(t, handler.NewCheckout(&capacityStub{verdict: domain.CapacityVerdict{Short: []string{"RS_PORT"}}}, refused).HandleReserve(context.Background(), cmd(sagaID)))
	require.NoError(t, handler.NewCheckout(&capacityStub{}, released).HandleRelease(context.Background(), cmd(sagaID)))

	for _, got := range []sent{granted.got[0], refused.got[0], released.got[0]} {
		doc, ok := iface[got.key]
		require.True(t, ok, "%s is documented", got.key)
		assert.Equal(t, keys(doc.Payload), keys(got.body), got.key)
	}
	for _, cmdKey := range []string{rabbitmq.CmdInventoryResourceReserve, rabbitmq.CmdInventoryResourceRelease} {
		assert.Contains(t, iface[cmdKey].Description, "resource-allocation", cmdKey)
	}
}
