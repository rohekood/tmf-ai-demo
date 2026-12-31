package domain

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestCollectionTerminalStates(t *testing.T) {
	for state, want := range map[string]bool{
		CollectionPending: false, CollectionCollecting: false, CollectionCharged: false,
		CollectionCollected: true, CollectionFailed: true, CollectionNotDue: true, CollectionSkipped: true,
	} {
		assert.Equal(t, want, Collection{State: state}.Terminal(), state)
	}
}

func TestCollectionBackoffDoublesUpToTheCap(t *testing.T) {
	assert.Equal(t, 30*time.Second, CollectionBackoff(1))
	assert.Equal(t, time.Minute, CollectionBackoff(2))
	assert.Equal(t, 2*time.Minute, CollectionBackoff(3))
	assert.Equal(t, 30*time.Second, CollectionBackoff(0), "no attempt yet: the base")
	assert.Equal(t, CollectionBackoffMax, CollectionBackoff(MaxCollectionAttempts+20), "never above the cap")
	for n := 1; n < 40; n++ {
		assert.LessOrEqual(t, CollectionBackoff(n), CollectionBackoffMax)
		assert.GreaterOrEqual(t, CollectionBackoff(n+1), CollectionBackoff(n), "never shorter than the one before")
	}
}

func TestNewCollectionIsPendingAndDueWhenTheBillIsIssued(t *testing.T) {
	at := time.Date(2026, 12, 10, 8, 0, 0, 0, time.UTC)
	c := NewCollection(Bill{ID: "b1", BillingAccountID: "c1", BillDate: at})
	assert.Equal(t, Collection{BillID: "b1", BillingAccountID: "c1", State: CollectionPending, NextAttemptAt: at, UpdatedAt: at}, c)
	assert.False(t, c.Terminal())
}

func TestCollectionPayment_FindsThePaymentOfTheBillsKey(t *testing.T) {
	assert.Equal(t, "bill-b1", CollectionKey("b1"))
	payments := []Payment{{ID: "p1", CorrelatorID: "saga-1"}, {ID: "p2", CorrelatorID: "bill-b2"}, {ID: "p3", CorrelatorID: "bill-b1"}}

	got, ok := CollectionPayment(payments, "b1")
	assert.True(t, ok)
	assert.Equal(t, "p3", got.ID)

	_, ok = CollectionPayment(payments, "b9")
	assert.False(t, ok)
}
