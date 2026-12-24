package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/credit-check/internal/adapter/handler"
	"tmf/services/credit-check/internal/core/domain"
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

func newHandler(pub *fakePublisher, exempt ...string) *handler.CreditHandler {
	uc := usecase.NewAssessCredit(domain.NewPolicy(exempt, nil), slog.New(slog.DiscardHandler))
	return handler.NewCreditHandler(uc, pub, slog.New(slog.DiscardHandler))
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
	payload := `{"customerId":"c-1","monthlyAmount":300,"currency":"EUR","tenureMonths":30,"arrearsAmount":100,"defaultsLast24Months":0}`

	require.NoError(t, newHandler(pub).HandleCreditCheck(rpcCtx(), []byte(payload)))

	got := reply(t, pub)
	assert.Equal(t, "c-1", got["customerId"])
	assert.Equal(t, "referred", got["decision"])
	assert.EqualValues(t, 400, got["score"])
	assert.Equal(t, []any{"TENURE_24M", "ARREARS", "HIGH_MONTHLY_COMMITMENT"}, got["reasons"])
	assert.Equal(t, domain.RuleSet, got["ruleSet"])
}

func TestHandleCreditCheckAnswersAnEmptyReasonListNotNull(t *testing.T) {
	pub := &fakePublisher{}
	require.NoError(t, newHandler(pub).HandleCreditCheck(rpcCtx(), []byte(`{"customerId":"c-1"}`)))
	assert.Equal(t, []any{}, reply(t, pub)["reasons"])
}

func TestHandleCreditCheckAppliesTheExemptionList(t *testing.T) {
	pub := &fakePublisher{}
	require.NoError(t, newHandler(pub, "vip-1").HandleCreditCheck(rpcCtx(), []byte(`{"customerId":"vip-1","defaultsLast24Months":4}`)))
	got := reply(t, pub)
	assert.Equal(t, "approved", got["decision"])
	assert.Equal(t, []any{"EXEMPT_CUSTOMER"}, got["reasons"])
}

// A caller that sent an invalid request still gets an answer, a safe error envelope, instead of
// waiting for its RPC timeout.
func TestHandleCreditCheckRepliesWithAnErrorEnvelopeForABadRequest(t *testing.T) {
	for name, payload := range map[string]string{
		"malformed json":   `{not json`,
		"no customer":      `{"monthlyAmount":5}`,
		"negative arrears": `{"customerId":"c-1","arrearsAmount":-1}`,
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
// safe because the assessment is a pure function of the request.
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

func (failingUseCase) Assess(context.Context, domain.Application) (domain.Assessment, error) {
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
	uc := usecase.NewAssessCredit(domain.NewPolicy(nil, nil), slog.New(slog.NewJSONHandler(&buf, nil)))
	pub := &fakePublisher{}
	h := handler.NewCreditHandler(uc, pub, slog.New(slog.DiscardHandler))

	payload := `{"customerId":"c-1","cartId":"cart-7","orderId":"order-5"}`
	require.NoError(t, h.HandleCreditCheck(rpcCtx(), []byte(payload)))

	assert.Contains(t, buf.String(), `"cartId":"cart-7"`)
	assert.Contains(t, buf.String(), `"orderId":"order-5"`)
	assert.Equal(t, "approved", reply(t, pub)["decision"])
}
