package usecase

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/core/domain"
)

const (
	canonLower = "0a1b2c3d-0000-4000-8000-abcdef012345"
	canonUpper = "0A1B2C3D-0000-4000-8000-ABCDEF012345"
)

// Customer ids are stored and looked up in the canonical form whatever spelling the event or the
// request carries, so the record is visible to its own customer (whose token claim is canonical).
func TestCustomerIDsAreCanonicalisedOnIngest(t *testing.T) {
	ctx := context.Background()
	for _, spelling := range []string{canonUpper, "{" + canonUpper + "}", "urn:uuid:" + canonUpper, "  " + canonLower + " "} {
		s, repo, _, cs := setupCustomers()
		cs.partyType = "Organization"
		e := domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: spelling,
			Items: json.RawMessage(`[{"unitAmount": 10}]`)}
		require.NoError(t, s.OrderCreated(ctx, e), spelling)
		require.NoError(t, s.OrderCompleted(ctx, e), spelling)
		require.NotEmpty(t, repo.messages)
		for _, m := range repo.messages {
			assert.Equal(t, canonLower, m.CustomerID, spelling)
		}
		for _, a := range repo.accruals {
			assert.Equal(t, canonLower, a.CustomerID, spelling)
		}
		require.NotEmpty(t, cs.asked)
		for _, asked := range cs.asked {
			assert.Equal(t, canonLower, asked, "the customer lookup uses the canonical id")
		}

		require.NoError(t, s.BillIssued(ctx, domain.BillEvent{BillID: uuid.NewString(), CustomerID: spelling, Period: "2026-01", Currency: "EUR",
			Gross: "1.00", AmountDue: "1.00", BillDate: "2026-02-01T00:00:00Z"}), spelling)
		assert.Equal(t, canonLower, repo.messages[len(repo.messages)-1].CustomerID, spelling)

		d := domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: spelling}
		require.NoError(t, s.RecordDeadLetter(ctx, d, domain.ErrInvalidEvent), spelling)
		assert.Equal(t, canonLower, repo.deadLetters[d.OrderID].CustomerID, spelling)

		repo.redeemAs = true
		_, err := s.Redeem(ctx, spelling, 1, "ref", "100.00", "EUR")
		require.NoError(t, err, spelling)
		assert.Equal(t, canonLower+"/1/ref", repo.redeemed[len(repo.redeemed)-1])

		_, _, err = s.ListMessages(ctx, spelling, 0, 10)
		require.NoError(t, err)
		_, err = s.ListAccounts(ctx, spelling)
		require.NoError(t, err)
		_, _, err = s.ListTransactions(ctx, spelling, 0, 10)
		require.NoError(t, err)
		assert.Equal(t, []string{canonLower, canonLower, canonLower}, repo.listedFor, spelling)
	}
}

// A customer id that is no uuid is only trimmed, and one that is blank is no customer.
func TestCustomerIDThatIsNoUUIDIsOnlyTrimmed(t *testing.T) {
	ctx := context.Background()
	s, repo, _ := setup()
	require.NoError(t, s.OrderCreated(ctx, domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "  Cust-1 "}))
	assert.Equal(t, "Cust-1", repo.messages[0].CustomerID)
	require.NoError(t, s.OrderCreated(ctx, domain.OrderEvent{OrderID: uuid.NewString(), CustomerID: "   "}))
	assert.Len(t, repo.messages, 1, "a blank customer id is no customer: nothing is sent")
	_, err := s.ListAccounts(ctx, "   ")
	assert.ErrorIs(t, err, domain.ErrInvalidRequest)
}
