package domain_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/billing-invoicing/internal/core/domain"
)

func TestTermination_CoversTheLaterChargesOfTheEndedItemOnly(t *testing.T) {
	end := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	byID := domain.Termination{OrderID: "o1", ItemKey: "i1", At: end}
	byPosition := domain.Termination{OrderID: "o1", ItemKey: "2", At: end}
	charge := func(order, item string) domain.RatedCharge { return domain.RatedCharge{OrderID: order, ItemID: item} }

	assert.True(t, byID.Covers(charge("o1", "i1"), end), "a charge rated at the end is not billed")
	assert.True(t, byID.Covers(charge("o1", "i1"), end.Add(time.Hour)))
	assert.False(t, byID.Covers(charge("o1", "i1"), end.Add(-time.Second)), "a charge rated before the end is the used period: it stays")
	assert.False(t, byID.Covers(charge("o1", "i2"), end), "another item of the order is not ended")
	assert.False(t, byID.Covers(charge("o2", "i1"), end), "nor the same item of another order")
	assert.True(t, byPosition.Covers(charge("o1", "#2"), end), "an item without an id is keyed by its position, with a hash")
	assert.True(t, byPosition.Covers(charge("o1", "2"), end))
}

func TestSelect_HoldsBackTheChargesRatedFromTheEndOfTheirProduct(t *testing.T) {
	before := rated(1) // rated 2026-12-10T08:00:00Z, the used period
	after := rated(2)
	after.Date = "2026-12-20T08:00:00Z"
	other := rated(3)
	other.ItemID = "i2"
	other.Date = "2026-12-20T08:00:00Z"
	ended := []domain.Termination{{OrderID: "o1", ItemKey: "i1", At: time.Date(2026, 12, 15, 0, 0, 0, 0, time.UTC)}}

	bills, held := domain.Select("c1", december(t), []domain.RatedCharge{before, after, other}, nil, ended, fullyPaid(), now, ids())

	require.Len(t, bills, 1)
	require.Len(t, bills[0].Lines, 2)
	assert.Equal(t, chargeID(1), bills[0].Lines[0].ChargeID, "the used period is still billed")
	assert.Equal(t, chargeID(3), bills[0].Lines[1].ChargeID, "another item of the order is billed")
	assert.Equal(t, []domain.HeldCharge{{ChargeID: chargeID(2), Reason: domain.HeldProductTerminated}}, held)
}

func TestTerminationEvent_Terminations(t *testing.T) {
	at := time.Date(2026, 12, 28, 10, 0, 0, 0, time.FixedZone("x", 3600))
	e := domain.TerminationEvent{OrderID: "term-1", CustomerID: "c1", Date: at, Items: []byte(
		`[{"id":"1","action":"delete","originalOrderId":"po-1","originalItemId":"i1"},{"id":"2","action":"add"},{"id":"3","action":"delete","originalOrderId":"po-1","originalItemId":"2"}]`)}

	account, got, err := e.Terminations()

	require.NoError(t, err)
	assert.Equal(t, "c1", account)
	assert.Equal(t, []domain.Termination{{OrderID: "po-1", ItemKey: "i1", At: at.UTC()}, {OrderID: "po-1", ItemKey: "2", At: at.UTC()}}, got)
	assert.Equal(t, time.UTC, got[0].At.Location())

	for name, mut := range map[string]func(*domain.TerminationEvent){
		"no customer":       func(e *domain.TerminationEvent) { e.CustomerID = "" },
		"no date":           func(e *domain.TerminationEvent) { e.Date = time.Time{} },
		"items not a list":  func(e *domain.TerminationEvent) { e.Items = []byte(`{}`) },
		"no delete item":    func(e *domain.TerminationEvent) { e.Items = []byte(`[{"action":"add"}]`) },
		"no original order": func(e *domain.TerminationEvent) { e.Items = []byte(`[{"action":"delete","originalItemId":"i"}]`) },
		"no original item":  func(e *domain.TerminationEvent) { e.Items = []byte(`[{"action":"delete","originalOrderId":"o"}]`) },
	} {
		bad := e
		mut(&bad)
		_, _, err := bad.Terminations()
		assert.ErrorIs(t, err, domain.ErrInvalidEvent, name)
	}
}
