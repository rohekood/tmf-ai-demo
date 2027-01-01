package usecase_test

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
	"tmf/services/credit-check/internal/usecase"
)

var now = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// fakeStore is the credit-history store: one history per customer id, a customer without one has
// a clean history, and err (when set) is what every lookup fails with. lookups counts the reads.
type fakeStore struct {
	byCustomer map[string]domain.CreditHistory
	err        error
	lookups    []string
}

func (f *fakeStore) Find(_ context.Context, customerID string) (domain.CreditHistory, error) {
	f.lookups = append(f.lookups, customerID)
	return f.byCustomer[customerID], f.err
}

// fakeBureau is the credit bureau: a customer it has no report for gets a clean one in the asked
// currency. err (when set) fails every lookup, and fn (when set) answers instead.
type fakeBureau struct {
	reports map[string]domain.BureauReport
	err     error
	fn      func(ctx context.Context, q domain.BureauQuery) (domain.BureauReport, error)
	queries []domain.BureauQuery
	// deadline is the deadline of the last call's context.
	deadline time.Time
}

func (f *fakeBureau) Lookup(ctx context.Context, q domain.BureauQuery) (domain.BureauReport, error) {
	f.queries = append(f.queries, q)
	f.deadline, _ = ctx.Deadline()
	if f.fn != nil {
		return f.fn(ctx, q)
	}
	if f.err != nil {
		return domain.BureauReport{}, f.err
	}
	if r, ok := f.reports[q.CustomerID]; ok {
		return r, nil
	}
	return domain.BureauReport{Currency: q.Currency}, nil
}

// fakeExemptions is the exemption store: the exemptions by customer id, and err (when set) fails
// every read. reads counts them.
type fakeExemptions struct {
	byCustomer map[string][]domain.Exemption
	err        error
	reads      []string
}

func (f *fakeExemptions) ActiveFor(_ context.Context, customerID string) ([]domain.Exemption, error) {
	f.reads = append(f.reads, customerID)
	return f.byCustomer[customerID], f.err
}
func (*fakeExemptions) List(context.Context, ports.ExemptionQuery) ([]domain.Exemption, int, error) {
	return nil, 0, nil
}
func (*fakeExemptions) Create(context.Context, string, domain.Exemption) (domain.Exemption, error) {
	return domain.Exemption{}, nil
}
func (*fakeExemptions) Revoke(context.Context, string, string, time.Time) (domain.Exemption, error) {
	return domain.Exemption{}, nil
}

func newUseCase(store *fakeStore, logger *slog.Logger) *usecase.AssessCredit {
	return newUseCaseWith(store, &fakeBureau{}, logger)
}

func newUseCaseWith(store *fakeStore, bureau *fakeBureau, logger *slog.Logger) *usecase.AssessCredit {
	return usecase.NewAssessCredit(mustPolicy(nil, nil), store, &fakeExemptions{}, bureau, time.Second, logger, func() time.Time { return now })
}

func discard() *slog.Logger { return slog.New(slog.DiscardHandler) }

// The facts the rules score come from the store, looked up by customer id.
func TestAssessScoresTheCustomersStoredHistory(t *testing.T) {
	store := &fakeStore{byCustomer: map[string]domain.CreditHistory{
		"c-1": {DefaultsLast24Months: 2},
		"c-2": {CustomerSince: now.AddDate(-3, 0, 0)},
		"c-3": {ArrearsAmount: 100},
	}}
	uc := newUseCase(store, discard())

	declined, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-1"})
	require.NoError(t, err)
	assert.Equal(t, domain.Declined, declined.Decision)
	assert.Equal(t, []domain.Reason{domain.ReasonPriorDefaults}, declined.Reasons)

	approved, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-2"})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, approved.Decision)
	assert.Equal(t, 610, approved.Score, "the tenure is measured from the stored customer-since date at the clock's now")

	referred, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-3"})
	require.NoError(t, err)
	assert.Equal(t, domain.Referred, referred.Decision)
	assert.Equal(t, []string{"c-1", "c-2", "c-3"}, store.lookups)
}

// A customer with no record has a clean one, not a failure.
func TestAssessScoresACustomerWithNoRecordAsClean(t *testing.T) {
	got, err := newUseCase(&fakeStore{}, discard()).Assess(context.Background(), domain.Request{CustomerID: "unknown", MonthlyAmount: 49.9})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	assert.Equal(t, 550, got.Score)
}

// A store that cannot be read is an error, never a clean record: the caller fails closed.
func TestAssessFailsWhenTheHistoryCannotBeRead(t *testing.T) {
	boom := errors.New("connection refused")
	_, err := newUseCase(&fakeStore{err: boom}, discard()).Assess(context.Background(), domain.Request{CustomerID: "c-1"})
	require.ErrorIs(t, err, boom)
	assert.NotErrorIs(t, err, domain.ErrInvalidApplication)
}

func TestAssessPropagatesValidationErrorsWithoutReadingTheStore(t *testing.T) {
	store := &fakeStore{}
	_, err := newUseCase(store, discard()).Assess(context.Background(), domain.Request{})
	require.ErrorIs(t, err, domain.ErrInvalidApplication)
	assert.Empty(t, store.lookups, "a request with no customer has nothing to look up")
}

func TestAssessPropagatesAnUnsupportedCurrency(t *testing.T) {
	_, err := newUseCase(&fakeStore{}, discard()).Assess(context.Background(), domain.Request{CustomerID: "c-1", Currency: "USD"})
	require.ErrorIs(t, err, domain.ErrUnsupportedCurrency)
}

// The decision is the audit trail of a credit check: it is logged with the customer, the
// outcome, the score and the reasons.
func TestAssessLogsTheDecision(t *testing.T) {
	var buf bytes.Buffer
	store := &fakeStore{byCustomer: map[string]domain.CreditHistory{"c-9": {ArrearsAmount: 100}}}
	uc := newUseCase(store, slog.New(slog.NewJSONHandler(&buf, nil)))
	_, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-9"})
	require.NoError(t, err)
	out := buf.String()
	for _, want := range []string{`"customerId":"c-9"`, `"decision":"referred"`, `"score":400`, `ARREARS`, domain.RuleSet} {
		assert.Contains(t, out, want)
	}
}

// docs/ANALYSIS_BROADBAND.md s.6.1: every log line carries orderId, customerId and cartId, so the
// decision of one checkout is found by either id. The caller passes the ids; they are not scored.
func TestAssessLogsTheCorrelationIDs(t *testing.T) {
	var buf bytes.Buffer
	uc := newUseCase(&fakeStore{}, slog.New(slog.NewJSONHandler(&buf, nil)))
	got, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-9", CartID: "cart-7", OrderID: "order-5"})
	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	out := buf.String()
	for _, want := range []string{`"customerId":"c-9"`, `"cartId":"cart-7"`, `"orderId":"order-5"`} {
		assert.Contains(t, out, want)
	}
}

// An exempt customer is approved without scoring: no history is read and the bureau is not
// asked (a call costs money and the customer needs no report), so a bureau outage cannot touch it.
func TestAssessDoesNotLookAnExemptCustomerUp(t *testing.T) {
	store, bureau := &fakeStore{}, &fakeBureau{err: errors.New("down")}
	uc := usecase.NewAssessCredit(mustPolicy([]string{"vip"}, nil), store, &fakeExemptions{}, bureau, time.Second, discard(), func() time.Time { return now })

	got, err := uc.Assess(context.Background(), domain.Request{CustomerID: "vip"})

	require.NoError(t, err)
	assert.Equal(t, domain.Approved, got.Decision)
	assert.Equal(t, []domain.Reason{domain.ReasonExempt}, got.Reasons)
	assert.Empty(t, store.lookups)
	assert.Empty(t, bureau.queries)
}

// A request that is refused is not looked up either; an exempt customer in a currency with no
// limits is still refused (the market has no credit policy, whoever asks).
func TestAssessDoesNotAskTheBureauForARefusedRequest(t *testing.T) {
	store, bureau := &fakeStore{}, &fakeBureau{}
	uc := usecase.NewAssessCredit(mustPolicy([]string{"vip"}, nil), store, &fakeExemptions{}, bureau, time.Second, discard(), func() time.Time { return now })

	_, err := uc.Assess(context.Background(), domain.Request{})
	require.ErrorIs(t, err, domain.ErrInvalidApplication)
	_, err = uc.Assess(context.Background(), domain.Request{CustomerID: "c-1", Currency: "USD"})
	require.ErrorIs(t, err, domain.ErrUnsupportedCurrency)
	_, err = uc.Assess(context.Background(), domain.Request{CustomerID: "vip", Currency: "USD"})
	require.ErrorIs(t, err, domain.ErrUnsupportedCurrency)

	assert.Empty(t, store.lookups)
	assert.Empty(t, bureau.queries)
}

// The bureau is asked once per assessment, for the customer and the request's currency
// (upper case, blank is EUR), under a deadline.
func TestAssessAsksTheBureauOnceInTheRequestsCurrency(t *testing.T) {
	limits := map[string]domain.Limits{"GBP": {ArrearsLargeFrom: 85, ArrearsHardLimit: 430, HighCommitmentFrom: 215}}
	bureau := &fakeBureau{}
	uc := usecase.NewAssessCredit(mustPolicy(nil, limits), &fakeStore{}, &fakeExemptions{}, bureau, 2*time.Second, discard(), func() time.Time { return now })

	_, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-1", Currency: " gbp "})
	require.NoError(t, err)
	_, err = uc.Assess(context.Background(), domain.Request{CustomerID: "c-2"})
	require.NoError(t, err)

	assert.Equal(t, []domain.BureauQuery{{CustomerID: "c-1", Currency: "GBP"}, {CustomerID: "c-2", Currency: "EUR"}}, bureau.queries)
	assert.WithinDuration(t, time.Now().Add(2*time.Second), bureau.deadline, time.Second)
}

func TestAssessGivesTheBureauTheDefaultDeadlineWhenNoneIsConfigured(t *testing.T) {
	bureau := &fakeBureau{}
	uc := usecase.NewAssessCredit(mustPolicy(nil, nil), &fakeStore{}, &fakeExemptions{}, bureau, 0, discard(), func() time.Time { return now })
	_, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-1"})
	require.NoError(t, err)
	assert.WithinDuration(t, time.Now().Add(usecase.DefaultBureauTimeout), bureau.deadline, time.Second)
}

// Where the own history and the bureau both know a default or an arrears, the worse counts, so a
// bureau that says clean never improves what the platform knows, nor the other way round.
func TestAssessScoresTheWorseOfTheHistoryAndTheBureau(t *testing.T) {
	store := &fakeStore{byCustomer: map[string]domain.CreditHistory{
		"own-defaults": {DefaultsLast24Months: 2},
		"own-arrears":  {ArrearsAmount: 600},
		"both":         {DefaultsLast24Months: 1, ArrearsAmount: 50},
	}}
	bureau := &fakeBureau{reports: map[string]domain.BureauReport{
		"own-defaults":    {Currency: "EUR"},
		"own-arrears":     {Currency: "EUR"},
		"bureau-defaults": {DefaultsLast24Months: 2, Currency: "EUR"},
		"bureau-arrears":  {ArrearsAmount: 520, Currency: "EUR"},
		"both":            {DefaultsLast24Months: 3, ArrearsAmount: 20, Currency: "EUR"},
	}}
	uc := newUseCaseWith(store, bureau, discard())

	for id, want := range map[string]struct {
		decision domain.Decision
		reasons  []domain.Reason
	}{
		"own-defaults":    {domain.Declined, []domain.Reason{domain.ReasonPriorDefaults}},
		"own-arrears":     {domain.Declined, []domain.Reason{domain.ReasonArrears, domain.ReasonArrearsLimit}},
		"bureau-defaults": {domain.Declined, []domain.Reason{domain.ReasonPriorDefaults}},
		"bureau-arrears":  {domain.Declined, []domain.Reason{domain.ReasonArrears, domain.ReasonArrearsLimit}},
		"both":            {domain.Declined, []domain.Reason{domain.ReasonPriorDefaults, domain.ReasonArrears}},
	} {
		got, err := uc.Assess(context.Background(), domain.Request{CustomerID: id})
		require.NoError(t, err, id)
		assert.Equal(t, want.decision, got.Decision, id)
		assert.Equal(t, want.reasons, got.Reasons, id)
	}
	// The worse of the two is one default (own) against 3 (bureau): the bureau's 3 count, not 4.
	got, err := uc.Assess(context.Background(), domain.Request{CustomerID: "both"})
	require.NoError(t, err)
	assert.Equal(t, 550-3*120-60, got.Score)
}

// A bureau that cannot answer is never an approval and never an internal error: the order is
// referred with BUREAU_UNAVAILABLE, on the facts the platform holds itself.
func TestAssessReferralWhenTheBureauFails(t *testing.T) {
	boom := errors.New("connection refused")
	store := &fakeStore{byCustomer: map[string]domain.CreditHistory{
		"long": {CustomerSince: now.AddDate(-3, 0, 0)},
		"bad":  {DefaultsLast24Months: 2},
	}}
	for name, tc := range map[string]struct {
		id      string
		want    domain.Decision
		reasons []domain.Reason
		score   int
	}{
		"a clean new customer":              {"new", domain.Referred, []domain.Reason{domain.ReasonBureauUnavailable}, 550},
		"a long customer who would pass":    {"long", domain.Referred, []domain.Reason{domain.ReasonTenure24, domain.ReasonBureauUnavailable}, 610},
		"a decline of the own facts stands": {"bad", domain.Declined, []domain.Reason{domain.ReasonPriorDefaults}, 310},
	} {
		t.Run(name, func(t *testing.T) {
			var buf bytes.Buffer
			uc := newUseCaseWith(store, &fakeBureau{err: boom}, slog.New(slog.NewJSONHandler(&buf, nil)))

			got, err := uc.Assess(context.Background(), domain.Request{CustomerID: tc.id, CartID: "cart-1", OrderID: "o-1"})

			require.NoError(t, err)
			assert.Equal(t, tc.want, got.Decision)
			assert.Equal(t, tc.reasons, got.Reasons)
			assert.Equal(t, tc.score, got.Score)
			assert.Contains(t, buf.String(), "credit bureau gave no usable answer")
			assert.Contains(t, buf.String(), "connection refused")
			assert.Contains(t, buf.String(), `"decision":"`+string(tc.want)+`"`)
		})
	}
}

// A report that fails validation is the same as no answer: it never moves a score.
func TestAssessReferralWhenTheBureauAnswersAnInvalidReport(t *testing.T) {
	for name, report := range map[string]domain.BureauReport{
		"negative defaults": {DefaultsLast24Months: -1, Currency: "EUR"},
		"negative arrears":  {ArrearsAmount: -5, Currency: "EUR"},
		"not a number":      {ArrearsAmount: math.NaN(), Currency: "EUR"},
		"another currency":  {Currency: "GBP"},
		"no currency":       {},
	} {
		t.Run(name, func(t *testing.T) {
			uc := newUseCaseWith(&fakeStore{}, &fakeBureau{reports: map[string]domain.BureauReport{"c-1": report}}, discard())

			got, err := uc.Assess(context.Background(), domain.Request{CustomerID: "c-1"})

			require.NoError(t, err)
			assert.Equal(t, domain.Referred, got.Decision)
			assert.Equal(t, []domain.Reason{domain.ReasonBureauUnavailable}, got.Reasons)
		})
	}
}

// assessWithin runs Assess and fails the test, rather than hanging it, when it has not returned
// within limit: a missing deadline shows as a failed assertion in milliseconds, not a package
// timeout minutes later.
func assessWithin(t *testing.T, uc *usecase.AssessCredit, ctx context.Context, req domain.Request, limit time.Duration) (domain.Assessment, time.Duration, error) {
	t.Helper()
	type result struct {
		a   domain.Assessment
		err error
	}
	done := make(chan result, 1)
	start := time.Now()
	go func() {
		a, err := uc.Assess(ctx, req)
		done <- result{a, err}
	}()
	select {
	case r := <-done:
		return r.a, time.Since(start), r.err
	case <-time.After(limit):
		t.Fatalf("Assess did not return within %s: the bureau deadline is not enforced", limit)
		return domain.Assessment{}, 0, nil
	}
}

// A bureau that does not answer within its deadline is an outage: the referral comes back after the
// deadline, not after the caller's own timeout. The fake honours the context here.
func TestAssessReferralWhenTheBureauIsSlow(t *testing.T) {
	bureau := &fakeBureau{fn: func(ctx context.Context, _ domain.BureauQuery) (domain.BureauReport, error) {
		<-ctx.Done()
		return domain.BureauReport{}, ctx.Err()
	}}
	uc := usecase.NewAssessCredit(mustPolicy(nil, nil), &fakeStore{}, &fakeExemptions{}, bureau, 20*time.Millisecond, discard(), func() time.Time { return now })

	got, took, err := assessWithin(t, uc, context.Background(), domain.Request{CustomerID: "c-1"}, 2*time.Second)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, took, 20*time.Millisecond)
	assert.Equal(t, domain.Referred, got.Decision)
	assert.Equal(t, []domain.Reason{domain.ReasonBureauUnavailable}, got.Reasons)
}

// An adapter that ignores the context must not hold Assess past the deadline: the use case
// returns the same referral at deadline plus a little, and the late answer the adapter gives
// afterwards is discarded (it must neither panic nor change the outcome already returned).
func TestAssessReferralWhenTheBureauIgnoresItsDeadline(t *testing.T) {
	release := make(chan struct{})
	finished := make(chan struct{})
	bureau := &fakeBureau{fn: func(_ context.Context, q domain.BureauQuery) (domain.BureauReport, error) {
		defer close(finished)
		<-release
		return domain.BureauReport{DefaultsLast24Months: 9, Currency: q.Currency}, nil
	}}
	uc := usecase.NewAssessCredit(mustPolicy(nil, nil), &fakeStore{}, &fakeExemptions{}, bureau, 50*time.Millisecond, discard(), func() time.Time { return now })

	got, took, err := assessWithin(t, uc, context.Background(), domain.Request{CustomerID: "c-1"}, 2*time.Second)

	require.NoError(t, err)
	assert.GreaterOrEqual(t, took, 50*time.Millisecond)
	assert.Less(t, took, time.Second)
	assert.Equal(t, domain.Referred, got.Decision)
	assert.Equal(t, []domain.Reason{domain.ReasonBureauUnavailable}, got.Reasons)

	// The adapter is blocked, so the goroutine that called it must be visible in the dump; if it is
	// not, the frame name below is stale and the wait further down would pass vacuously.
	require.True(t, lookupGoroutineAlive(), "no lookupBureau goroutine in the stack dump while the adapter is blocked: the frame name matched by lookupGoroutineAlive is stale")

	close(release)
	select {
	case <-finished: // the late call ended; its buffered answer is dropped with the channel
	case <-time.After(2 * time.Second):
		t.Fatal("the late bureau call did not end")
	}
	// The adapter returned, but the goroutine that called it must also end: it still has to hand
	// its answer over, and that send must not block for want of a reader.
	require.Eventually(t, func() bool { return !lookupGoroutineAlive() }, 2*time.Second, 5*time.Millisecond,
		"the bureau goroutine is still alive after the adapter returned: its answer send is blocked")
}

// lookupGoroutineAlive reports whether a goroutine started by AssessCredit.lookupBureau still
// exists (it is identified by its function name in the all-goroutines stack dump).
func lookupGoroutineAlive() bool {
	buf := make([]byte, 1<<16)
	for {
		n := runtime.Stack(buf, true)
		if n < len(buf) {
			return strings.Contains(string(buf[:n]), "(*AssessCredit).lookupBureau.func")
		}
		buf = make([]byte, 2*len(buf))
	}
}

// A caller that gives up while an adapter that ignores the context is still busy gets its error
// at once, not after the bureau deadline.
func TestAssessFailsAtOnceWhenTheCallerGivesUpOnABureauIgnoringItsContext(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	bureau := &fakeBureau{fn: func(context.Context, domain.BureauQuery) (domain.BureauReport, error) {
		<-release
		return domain.BureauReport{}, nil
	}}
	uc := usecase.NewAssessCredit(mustPolicy(nil, nil), &fakeStore{}, &fakeExemptions{}, bureau, time.Minute, discard(), func() time.Time { return now })
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()

	_, _, err := assessWithin(t, uc, ctx, domain.Request{CustomerID: "c-1"}, 2*time.Second)

	require.ErrorIs(t, err, context.DeadlineExceeded)
}

// The caller giving up is not a bureau outage: there is no one to answer, so no decision is made
// or logged.
func TestAssessFailsWhenTheCallerGivesUpDuringTheBureauCall(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	bureau := &fakeBureau{fn: func(ctx context.Context, _ domain.BureauQuery) (domain.BureauReport, error) {
		cancel()
		return domain.BureauReport{}, ctx.Err()
	}}
	var buf bytes.Buffer

	_, err := newUseCaseWith(&fakeStore{}, bureau, slog.New(slog.NewJSONHandler(&buf, nil))).Assess(ctx, domain.Request{CustomerID: "c-1"})

	require.ErrorIs(t, err, context.Canceled)
	assert.Empty(t, buf.String())
}

// The platform's own history is read first: when it cannot be, the bureau is not asked and the
// caller fails closed, as before.
func TestAssessDoesNotAskTheBureauWhenTheHistoryCannotBeRead(t *testing.T) {
	bureau := &fakeBureau{}
	_, err := newUseCaseWith(&fakeStore{err: errors.New("db down")}, bureau, discard()).Assess(context.Background(), domain.Request{CustomerID: "c-1"})
	require.Error(t, err)
	assert.Empty(t, bureau.queries)
}

// A corrupt history (a negative count or amount that the table's CHECK should have refused) is no
// decision, and the bureau's clean report does not paper over it.
func TestAssessFailsOnACorruptHistory(t *testing.T) {
	for name, h := range map[string]domain.CreditHistory{
		"defaults": {DefaultsLast24Months: -1},
		"arrears":  {ArrearsAmount: -1},
	} {
		t.Run(name, func(t *testing.T) {
			store := &fakeStore{byCustomer: map[string]domain.CreditHistory{"c-1": h}}
			_, err := newUseCase(store, discard()).Assess(context.Background(), domain.Request{CustomerID: "c-1"})
			require.ErrorContains(t, err, "the stored record is corrupt")
			assert.NotErrorIs(t, err, domain.ErrInvalidApplication)
		})
	}
}
