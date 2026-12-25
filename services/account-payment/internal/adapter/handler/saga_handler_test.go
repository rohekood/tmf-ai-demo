package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/domain"
)

type published struct {
	exchange, key string
	body          map[string]string
}

type recordingReplier struct {
	out []published
	err error
}

func (r *recordingReplier) Publish(_ context.Context, exchange, key string, body any) error {
	if r.err != nil {
		return r.err
	}
	r.out = append(r.out, published{exchange, key, body.(map[string]string)})
	return nil
}

// sagaStub is a use case whose saga operations are scripted and recorded.
type sagaStub struct {
	stub
	authResult domain.SagaPaymentResult
	voidResult string
	gotAuth    domain.SagaPayment
	gotVoid    [2]string
	calls      int
}

func (s *sagaStub) AuthorizeSagaPayment(_ context.Context, p domain.SagaPayment) (domain.SagaPaymentResult, error) {
	s.calls++
	s.gotAuth = p
	return s.authResult, s.err
}

func (s *sagaStub) VoidSagaPayment(_ context.Context, sagaID, reason string) (string, error) {
	s.calls++
	s.gotVoid = [2]string{sagaID, reason}
	return s.voidResult, s.err
}

const cmdSaga = "6f1c0e1e-8f0e-4a43-b9c4-6a7b8c9d0e1f"

func TestHandleAuthorizeAnswersAuthorized(t *testing.T) {
	s := &sagaStub{authResult: domain.SagaPaymentResult{Authorized: true, TransactionID: "mock-1"}}
	out := &recordingReplier{}
	payload := `{"sagaId":"` + cmdSaga + `","customerId":"cust-1","amount":{"value":36.3,"currency":"EUR"},"paymentMethodToken":"tok_visa_mock","description":"Checkout of cart c1"}`

	require.NoError(t, NewSagaHandler(s, out).HandleAuthorize(context.Background(), []byte(payload)))

	assert.Equal(t, domain.SagaPayment{
		SagaID: cmdSaga, CustomerID: "cust-1", Currency: "EUR", AmountMinor: 3630,
		PaymentMethodID: "tok_visa_mock", Description: "Checkout of cart c1",
	}, s.gotAuth, "the amount is read from the JSON text, in minor units")
	assert.Equal(t, []published{{"ex.domain.order", "evt.payment.transaction.authorized", map[string]string{"sagaId": cmdSaga, "transactionId": "mock-1"}}}, out.out)
}

func TestHandleAuthorizeAnswersDeclined(t *testing.T) {
	s := &sagaStub{authResult: domain.SagaPaymentResult{Reason: domain.DeclineNoBillingAccount}}
	out := &recordingReplier{}
	require.NoError(t, NewSagaHandler(s, out).HandleAuthorize(context.Background(),
		[]byte(`{"sagaId":"`+cmdSaga+`","amount":{"value":10,"currency":"EUR"},"paymentMethodToken":"t"}`)))
	assert.Equal(t, []published{{"ex.domain.order", "evt.payment.transaction.declined", map[string]string{"sagaId": cmdSaga, "reason": "BillingAccountNotFound"}}}, out.out)
}

func TestHandleAuthorizeFreeCartPassesZero(t *testing.T) {
	s := &sagaStub{authResult: domain.SagaPaymentResult{Authorized: true, TransactionID: "free-x"}}
	require.NoError(t, NewSagaHandler(s, &recordingReplier{}).HandleAuthorize(context.Background(),
		[]byte(`{"sagaId":"`+cmdSaga+`","amount":{"value":0,"currency":"EUR"}}`)))
	assert.Zero(t, s.gotAuth.AmountMinor)
}

func TestHandleAuthorizeDeclinesAnInvalidAmountWithoutTheUseCase(t *testing.T) {
	for name, amount := range map[string]string{
		"absent":        ``,
		"null":          `"amount":null,`,
		"value null":    `"amount":{"value":null,"currency":"EUR"},`,
		"value missing": `"amount":{"currency":"EUR"},`,
		"negative":      `"amount":{"value":-5,"currency":"EUR"},`,
		"too precise":   `"amount":{"value":12.345,"currency":"EUR"},`,
		"exponent":      `"amount":{"value":1e3,"currency":"EUR"},`,
		"bare number":   `"amount":12,`,
		"value is text": `"amount":{"value":"12","currency":"EUR"},`,
		"currency is 5": `"amount":{"value":12,"currency":5},`,
	} {
		t.Run(name, func(t *testing.T) {
			s := &sagaStub{}
			out := &recordingReplier{}
			require.NoError(t, NewSagaHandler(s, out).HandleAuthorize(context.Background(),
				[]byte(`{`+amount+`"sagaId":"`+cmdSaga+`"}`)))
			assert.Zero(t, s.calls, "no money is asked for")
			assert.Equal(t, []published{{"ex.domain.order", "evt.payment.transaction.declined", map[string]string{"sagaId": cmdSaga, "reason": "InvalidAmount"}}}, out.out)
		})
	}
}

func TestHandleAuthorizeDeadLettersWhatCannotBeAnswered(t *testing.T) {
	for name, payload := range map[string]string{
		"not json":      `{"sagaId":`,
		"empty":         ``,
		"id not text":   `{"sagaId":5}`,
		"no saga id":    `{"amount":{"value":1,"currency":"EUR"}}`,
		"blank saga id": `{"sagaId":"  "}`,
	} {
		t.Run(name, func(t *testing.T) {
			out := &recordingReplier{}
			err := NewSagaHandler(&sagaStub{}, out).HandleAuthorize(context.Background(), []byte(payload))
			require.Error(t, err)
			assert.True(t, rabbitmq.IsPermanent(err))
			assert.Empty(t, out.out)
		})
	}
}

func TestHandleAuthorizeRetriesWhatMayWorkLater(t *testing.T) {
	errBoom := errors.New("db down")
	s := &sagaStub{}
	s.err = errBoom
	out := &recordingReplier{}
	err := NewSagaHandler(s, out).HandleAuthorize(context.Background(), []byte(`{"sagaId":"`+cmdSaga+`","amount":{"value":1,"currency":"EUR"}}`))
	require.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err))
	assert.Empty(t, out.out)

	// An invalid-request error from the use case is permanent.
	s.err = domain.ErrInvalid
	err = NewSagaHandler(s, out).HandleAuthorize(context.Background(), []byte(`{"sagaId":"`+cmdSaga+`","amount":{"value":1,"currency":"EUR"}}`))
	assert.True(t, rabbitmq.IsPermanent(err))
}

func TestHandleAuthorizeReturnsAPublishFailureSoTheCommandIsRedelivered(t *testing.T) {
	boom := errors.New("broker down")
	s := &sagaStub{authResult: domain.SagaPaymentResult{Authorized: true, TransactionID: "t"}}
	err := NewSagaHandler(s, &recordingReplier{err: boom}).HandleAuthorize(context.Background(), []byte(`{"sagaId":"`+cmdSaga+`","amount":{"value":1,"currency":"EUR"}}`))
	assert.ErrorIs(t, err, boom)
	err = NewSagaHandler(s, &recordingReplier{err: boom}).HandleAuthorize(context.Background(), []byte(`{"sagaId":"`+cmdSaga+`","amount":{"value":-1,"currency":"EUR"}}`))
	assert.ErrorIs(t, err, boom, "also the decline of an invalid amount")
}

func TestHandleVoidAnswersWithTheResult(t *testing.T) {
	for _, result := range []string{domain.VoidResultVoided, domain.VoidResultAlreadyVoided, domain.VoidResultNotAuthorized} {
		s := &sagaStub{voidResult: result}
		out := &recordingReplier{}
		require.NoError(t, NewSagaHandler(s, out).HandleVoid(context.Background(), []byte(`{"sagaId":"`+cmdSaga+`","reason":"SagaTimedOut"}`)))
		assert.Equal(t, [2]string{cmdSaga, "SagaTimedOut"}, s.gotVoid)
		assert.Equal(t, []published{{"ex.domain.order", "evt.payment.voided", map[string]string{"sagaId": cmdSaga, "result": result}}}, out.out)
	}
}

func TestHandleVoidFailures(t *testing.T) {
	out := &recordingReplier{}
	for name, payload := range map[string]string{"not json": `x`, "no saga id": `{"reason":"r"}`} {
		err := NewSagaHandler(&sagaStub{stub: stub{err: domain.ErrInvalid}}, out).HandleVoid(context.Background(), []byte(payload))
		assert.True(t, rabbitmq.IsPermanent(err), name)
	}
	boom := errors.New("db down")
	s := &sagaStub{}
	s.err = boom
	err := NewSagaHandler(s, out).HandleVoid(context.Background(), []byte(`{"sagaId":"`+cmdSaga+`"}`))
	require.ErrorIs(t, err, boom)
	assert.False(t, rabbitmq.IsPermanent(err))
	assert.Empty(t, out.out)

	err = NewSagaHandler(&sagaStub{voidResult: "voided"}, &recordingReplier{err: boom}).HandleVoid(context.Background(), []byte(`{"sagaId":"`+cmdSaga+`"}`))
	assert.ErrorIs(t, err, boom)
}
