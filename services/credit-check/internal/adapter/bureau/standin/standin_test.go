package standin_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/adapter/bureau/standin"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports/bureaucontract"
)

// store is the credit-history store the stand-in reads.
type store struct {
	byCustomer map[string]domain.CreditHistory
	err        error
	reads      int
}

func (s *store) Find(_ context.Context, id string) (domain.CreditHistory, error) {
	s.reads++
	return s.byCustomer[id], s.err
}

func fixtureStore() *store {
	return &store{byCustomer: map[string]domain.CreditHistory{
		"known":     {DefaultsLast24Months: 2, ArrearsAmount: 12.5},
		"malformed": {DefaultsLast24Months: -1},
	}}
}

func eur(id string) domain.BureauQuery { return domain.BureauQuery{CustomerID: id, Currency: "EUR"} }

// The stand-in passes the contract every bureau adapter must pass.
func TestStandInPassesTheBureauContract(t *testing.T) {
	b := standin.New(fixtureStore(), standin.Options{
		UnavailableIDs: []string{"down"}, SlowIDs: []string{"slow"}, Delay: time.Hour,
	})
	bureaucontract.Run(t, b, bureaucontract.Fixture{
		Known:       eur("known"),
		Want:        domain.BureauReport{DefaultsLast24Months: 2, ArrearsAmount: 12.5, Currency: "EUR"},
		Unknown:     eur("unknown"),
		Unreachable: eur("down"),
		Slow:        eur("slow"),
		Deadline:    50 * time.Millisecond,
		Malformed:   eur("malformed"),
	})
}

func TestLookupReportsTheHistoryInTheAskedCurrency(t *testing.T) {
	b := standin.New(fixtureStore(), standin.Options{})
	got, err := b.Lookup(context.Background(), domain.BureauQuery{CustomerID: "known", Currency: "GBP"})
	require.NoError(t, err)
	assert.Equal(t, domain.BureauReport{DefaultsLast24Months: 2, ArrearsAmount: 12.5, Currency: "GBP"}, got)
}

func TestLookupFailsWhenTheHistoryCannotBeRead(t *testing.T) {
	boom := errors.New("db down")
	_, err := standin.New(&store{err: boom}, standin.Options{}).Lookup(context.Background(), eur("known"))
	require.ErrorIs(t, err, boom)
}

func TestLookupFailsForAnUnavailableSubjectWithoutReading(t *testing.T) {
	st := fixtureStore()
	b := standin.New(st, standin.Options{UnavailableIDs: []string{" down ", ""}})
	_, err := b.Lookup(context.Background(), eur("down"))
	require.ErrorIs(t, err, standin.ErrUnavailable)
	assert.Zero(t, st.reads)
	_, err = b.Lookup(context.Background(), eur("known"))
	require.NoError(t, err, "the blank id in the list names nobody")
}

func TestASlowSubjectTakesTheDelayAndOthersDoNot(t *testing.T) {
	b := standin.New(fixtureStore(), standin.Options{SlowIDs: []string{"slow"}, Delay: 40 * time.Millisecond})

	start := time.Now()
	_, err := b.Lookup(context.Background(), eur("known"))
	require.NoError(t, err)
	assert.Less(t, time.Since(start), 30*time.Millisecond)

	start = time.Now()
	_, err = b.Lookup(context.Background(), eur("slow"))
	require.NoError(t, err)
	assert.GreaterOrEqual(t, time.Since(start), 40*time.Millisecond)
}

func TestASlowSubjectIsCutOffByTheContext(t *testing.T) {
	b := standin.New(fixtureStore(), standin.Options{SlowIDs: []string{"slow"}})
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err := b.Lookup(ctx, eur("slow"))
	require.ErrorIs(t, err, context.DeadlineExceeded)
}

func TestTheDefaultDelayOutlastsAnyDeadline(t *testing.T) {
	assert.GreaterOrEqual(t, standin.DefaultSlowDelay, time.Minute)
}
