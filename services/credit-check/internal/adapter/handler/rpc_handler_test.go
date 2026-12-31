package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/handler"
	"tmf/services/credit-check/internal/core/domain"
	"tmf/services/credit-check/internal/core/ports"
	"tmf/services/credit-check/internal/usecase"
)

// published is one PublishToQueue call.
type published struct {
	queue, correlationID string
	body                 any
}

// fakePublisher records the replies.
type fakePublisher struct {
	calls []published
	err   error
}

func (f *fakePublisher) Publish(context.Context, string, string, any) error { return nil }
func (f *fakePublisher) PublishToQueue(_ context.Context, q, c string, body any) error {
	f.calls = append(f.calls, published{q, c, body})
	return f.err
}
func (f *fakePublisher) DeclareTopicExchange(string, bool, bool, bool, bool) error { return nil }
func (f *fakePublisher) Close() error                                              { return nil }

// fakeStore is the credit-history store: a customer without an entry has a clean history, and
// err (when set) fails every lookup.
type fakeStore struct {
	byCustomer map[string]domain.CreditHistory
	err        error
}

func (f fakeStore) Find(_ context.Context, customerID string) (domain.CreditHistory, error) {
	return f.byCustomer[customerID], f.err
}

// noExemptions is an exemption store that holds nothing.
type noExemptions struct{}

func (noExemptions) ActiveFor(context.Context, string) ([]domain.Exemption, error) { return nil, nil }
func (noExemptions) List(context.Context, ports.ExemptionQuery) ([]domain.Exemption, int, error) {
	return nil, 0, nil
}
func (noExemptions) Create(context.Context, string, domain.Exemption) (domain.Exemption, error) {
	return domain.Exemption{}, nil
}
func (noExemptions) Revoke(context.Context, string, string, time.Time) (domain.Exemption, error) {
	return domain.Exemption{}, nil
}

var testNow = time.Date(2026, 12, 24, 12, 0, 0, 0, time.UTC)

// fakeBureau is the credit bureau: a clean report in the asked currency, or err when set.
type fakeBureau struct{ err error }

func (f fakeBureau) Lookup(_ context.Context, q domain.BureauQuery) (domain.BureauReport, error) {
	return domain.BureauReport{Currency: q.Currency}, f.err
}

func handlerOver(store fakeStore, pub *fakePublisher, exempt ...string) *handler.CreditHandler {
	return handlerWithBureau(store, fakeBureau{}, pub, exempt...)
}

func handlerWithBureau(store fakeStore, bureau fakeBureau, pub *fakePublisher, exempt ...string) *handler.CreditHandler {
	uc := usecase.NewAssessCredit(mustPolicy(exempt, nil), store, noExemptions{}, bureau, time.Second, slog.New(slog.DiscardHandler), func() time.Time { return testNow })
	return handler.NewCreditHandler(uc, pub, slog.New(slog.DiscardHandler))
}

func newHandler(pub *fakePublisher, exempt ...string) *handler.CreditHandler {
	return handlerOver(fakeStore{}, pub, exempt...)
}

func rpcCtx() context.Context {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "amq.rabbitmq.reply-to.x")
	return context.WithValue(ctx, rabbitmq.ContextKeyAMQPCorrelationID, "corr-1")
}

// reply decodes the one reply the handler published.
func reply(t *testing.T, pub *fakePublisher) map[string]any {
	t.Helper()
	require.Len(t, pub.calls, 1)
	assert.Equal(t, "amq.rabbitmq.reply-to.x", pub.calls[0].queue)
	assert.Equal(t, "corr-1", pub.calls[0].correlationID)
	raw, err := json.Marshal(pub.calls[0].body)
	require.NoError(t, err)
	var m map[string]any
	require.NoError(t, json.Unmarshal(raw, &m))
	return m
}

func TestHandleCreditCheckAnswersWithTheDecision(t *testing.T) {
	pub := &fakePublisher{}
	payload := `{"customerId":"c-1","monthlyAmount":300,"currency":"EUR"}`
	store := fakeStore{byCustomer: map[string]domain.CreditHistory{
		"c-1": {CustomerSince: testNow.AddDate(-3, 0, 0), ArrearsAmount: 100}}}

	require.NoError(t, handlerOver(store, pub).HandleCreditCheck(rpcCtx(), []byte(payload)))

	got := reply(t, pub)
	assert.Equal(t, "c-1", got["customerId"])
	assert.Equal(t, "referred", got["decision"])
	assert.EqualValues(t, 400, got["score"])
	assert.Equal(t, []any{"TENURE_24M", "ARREARS", "HIGH_MONTHLY_COMMITMENT"}, got["reasons"])
	assert.Equal(t, domain.RuleSet, got["ruleSet"])
}

// The facts are the store's, not the caller's: a caller that still sends them (an old client) has
// them ignored, so a clean customer cannot be declared in default and a defaulter cannot be
// declared clean.
func TestHandleCreditCheckIgnoresFactsSentByTheCaller(t *testing.T) {
	store := fakeStore{byCustomer: map[string]domain.CreditHistory{"bad": {DefaultsLast24Months: 3}}}

	pub := &fakePublisher{}
	forged := `{"customerId":"bad","tenureMonths":99,"defaultsLast24Months":0,"arrearsAmount":0}`
	require.NoError(t, handlerOver(store, pub).HandleCreditCheck(rpcCtx(), []byte(forged)))
	assert.Equal(t, "declined", reply(t, pub)["decision"])

	pub = &fakePublisher{}
	smeared := `{"customerId":"clean","tenureMonths":0,"defaultsLast24Months":9,"arrearsAmount":900}`
	require.NoError(t, handlerOver(store, pub).HandleCreditCheck(rpcCtx(), []byte(smeared)))
	assert.Equal(t, "approved", reply(t, pub)["decision"])
}

// A history that cannot be read is no decision: an internal error, never a clean approval.
func TestHandleCreditCheckAnswersInternalWhenTheHistoryCannotBeRead(t *testing.T) {
	pub := &fakePublisher{}
	require.NoError(t, handlerOver(fakeStore{err: errors.New("db down")}, pub).HandleCreditCheck(rpcCtx(), []byte(`{"customerId":"c-1"}`)))
	got := reply(t, pub)
	assert.Equal(t, "internal", got["code"])
	assert.NotContains(t, got, "decision")
}

func TestHandleCreditCheckAnswersAnEmptyReasonListNotNull(t *testing.T) {
	pub := &fakePublisher{}
	require.NoError(t, newHandler(pub).HandleCreditCheck(rpcCtx(), []byte(`{"customerId":"c-1"}`)))
	assert.Equal(t, []any{}, reply(t, pub)["reasons"])
}

func TestHandleCreditCheckAppliesTheExemptionList(t *testing.T) {
	pub := &fakePublisher{}
	store := fakeStore{byCustomer: map[string]domain.CreditHistory{"vip-1": {DefaultsLast24Months: 4}}}
	require.NoError(t, handlerOver(store, pub, "vip-1").HandleCreditCheck(rpcCtx(), []byte(`{"customerId":"vip-1"}`)))
	got := reply(t, pub)
	assert.Equal(t, "approved", got["decision"])
	assert.Equal(t, []any{"EXEMPT_CUSTOMER"}, got["reasons"])
}

// A caller that sent an invalid request still gets an answer, a safe error envelope, instead of
// waiting for its RPC timeout.
func TestHandleCreditCheckRepliesWithAnErrorEnvelopeForABadRequest(t *testing.T) {
	for name, payload := range map[string]string{
		"malformed json":  `{not json`,
		"no customer":     `{"monthlyAmount":5}`,
		"negative amount": `{"customerId":"c-1","monthlyAmount":-1}`,
	} {
		t.Run(name, func(t *testing.T) {
			pub := &fakePublisher{}
			require.NoError(t, newHandler(pub).HandleCreditCheck(rpcCtx(), []byte(payload)))
			got := reply(t, pub)
			assert.Equal(t, "invalid_request", got["code"])
			assert.NotEmpty(t, got["error"])
			assert.NotContains(t, got, "decision")
		})
	}
}

// A currency with no configured limits gets its own code, not invalid_request, so the caller can
// tell "your request is malformed" from "this market has no credit policy".
func TestHandleCreditCheckAnswersAnUnsupportedCurrencyWithItsOwnCode(t *testing.T) {
	pub := &fakePublisher{}
	require.NoError(t, newHandler(pub).HandleCreditCheck(rpcCtx(), []byte(`{"customerId":"c-1","currency":"GBP"}`)))
	got := reply(t, pub)
	assert.Equal(t, "unsupported_currency", got["code"])
	assert.Contains(t, got["error"], "GBP")
	assert.NotContains(t, got, "decision")
}

func TestHandleCreditCheckDoesNotLeakParserDetails(t *testing.T) {
	pub := &fakePublisher{}
	require.NoError(t, newHandler(pub).HandleCreditCheck(rpcCtx(), []byte(`{not json`)))
	assert.Equal(t, "request is not valid JSON", reply(t, pub)["error"])
}

// A request without a reply destination can never be answered, however often it is redelivered:
// it is dead-lettered at once.
func TestHandleCreditCheckWithoutReplyDestinationIsPermanent(t *testing.T) {
	for name, ctx := range map[string]context.Context{
		"no reply-to":       context.WithValue(context.Background(), rabbitmq.ContextKeyAMQPCorrelationID, "c"),
		"no correlation id": context.WithValue(context.Background(), rabbitmq.ContextKeyReplyTo, "q"),
	} {
		for payloadName, payload := range map[string]string{"valid": `{"customerId":"c-1"}`, "invalid": `{`} {
			t.Run(name+"/"+payloadName, func(t *testing.T) {
				pub := &fakePublisher{}
				err := newHandler(pub).HandleCreditCheck(ctx, []byte(payload))
				require.Error(t, err)
				assert.True(t, rabbitmq.IsPermanent(err))
				assert.Empty(t, pub.calls)
			})
		}
	}
}

// A reply that fails to publish is a transient error: the consumer retries the command, which is
// safe because assessing only reads the history store.
func TestHandleCreditCheckReturnsThePublishError(t *testing.T) {
	boom := errors.New("broker down")
	for _, payload := range []string{`{"customerId":"c-1"}`, `{`} {
		pub := &fakePublisher{err: boom}
		err := newHandler(pub).HandleCreditCheck(rpcCtx(), []byte(payload))
		require.ErrorIs(t, err, boom)
		assert.False(t, rabbitmq.IsPermanent(err))
	}
}

type failingUseCase struct{}

func (failingUseCase) Assess(context.Context, domain.Request) (domain.Assessment, error) {
	return domain.Assessment{}, errors.New("secret internal detail")
}

// Anything but a validation error is internal: logged, never sent.
func TestHandleCreditCheckHidesInternalErrors(t *testing.T) {
	pub := &fakePublisher{}
	h := handler.NewCreditHandler(failingUseCase{}, pub, slog.New(slog.DiscardHandler))
	require.NoError(t, h.HandleCreditCheck(rpcCtx(), []byte(`{"customerId":"c-1"}`)))
	got := reply(t, pub)
	assert.Equal(t, "internal", got["code"])
	assert.Equal(t, "internal error", got["error"])
}

type recordingConsumer struct {
	keys []string
	err  error
}

func (r *recordingConsumer) Subscribe(key string, _ rabbitmq.ConsumerHandler) error {
	r.keys = append(r.keys, key)
	return r.err
}
func (*recordingConsumer) Close() error { return nil }

func TestBindSubscribesTheCommand(t *testing.T) {
	c := &recordingConsumer{}
	require.NoError(t, newHandler(&fakePublisher{}).Bind(c))
	assert.Equal(t, []string{handler.CmdCreditCheckAssess}, c.keys)
	assert.Equal(t, "cmd.credit.check.assess", handler.CmdCreditCheckAssess)
}

func TestBindReportsASubscribeFailure(t *testing.T) {
	err := newHandler(&fakePublisher{}).Bind(&recordingConsumer{err: errors.New("bind refused")})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "cmd.credit.check.assess")
}

// The correlation ids of the command reach the decision log line, whoever asked.
func TestHandleCreditCheckLogsTheCommandsCorrelationIDs(t *testing.T) {
	var buf bytes.Buffer
	uc := usecase.NewAssessCredit(mustPolicy(nil, nil), fakeStore{}, noExemptions{}, fakeBureau{}, time.Second, slog.New(slog.NewJSONHandler(&buf, nil)), func() time.Time { return testNow })
	pub := &fakePublisher{}
	h := handler.NewCreditHandler(uc, pub, slog.New(slog.DiscardHandler))

	payload := `{"customerId":"c-1","cartId":"cart-7","orderId":"order-5"}`
	require.NoError(t, h.HandleCreditCheck(rpcCtx(), []byte(payload)))

	assert.Contains(t, buf.String(), `"cartId":"cart-7"`)
	assert.Contains(t, buf.String(), `"orderId":"order-5"`)
	assert.Equal(t, "approved", reply(t, pub)["decision"])
}

// A bureau outage is an answer, not an internal error: a referral the order is held on, with the
// reason code the callers carry on (BFF and POCV). It is never an approval.
func TestHandleCreditCheckAnswersAReferralWhenTheBureauIsDown(t *testing.T) {
	pub := &fakePublisher{}
	h := handlerWithBureau(fakeStore{}, fakeBureau{err: errors.New("bureau unreachable")}, pub)

	require.NoError(t, h.HandleCreditCheck(rpcCtx(), []byte(`{"customerId":"c-1","monthlyAmount":49.9,"currency":"EUR"}`)))

	got := reply(t, pub)
	assert.Equal(t, "referred", got["decision"])
	assert.Equal(t, []any{"BUREAU_UNAVAILABLE"}, got["reasons"])
	assert.Nil(t, got["error"])
}
