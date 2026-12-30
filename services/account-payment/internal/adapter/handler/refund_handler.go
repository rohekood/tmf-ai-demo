package handler

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

// ScopeRefundAny is the scope that lets an operator refund the bill payment of any customer
// (docs/architecture/API_AUTH.md). Operators only, no customer variant: money moves back to the
// payment method, so grant it to named operators, never to a customer-facing or service credential.
const ScopeRefundAny = "payment:refund:any"

// maxReasonLen bounds the operator's reason, which is logged with the actor.
const maxReasonLen = 255

// operatorRefund is what the refund route needs beyond the use case: who may call it and where
// the notice goes.
type operatorRefund struct {
	auth apiauth.Authenticator
	out  Replier
}

// WithOperatorRefund adds POST .../payment/{id}/refund, the operator's refund of a payment that
// names a customer bill: every request needs a valid bearer token of auth (401) carrying
// ScopeRefundAny (403, checked before the id or body is read), and the refund is announced on out
// as evt.payment.refunded, which carries the billing account so Billing and Invoicing reverses the
// allocation at once. The rest of the API stays as open as it was
// (gap-025-account-payment-api-auth).
func WithOperatorRefund(auth apiauth.Authenticator, out Replier) RestOption {
	return func(h *RestHandler) { h.refund = &operatorRefund{auth: auth, out: out} }
}

func (o *operatorRefund) handler(uc ports.UseCase) http.Handler {
	return apiauth.Middleware(o.auth)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := apiauth.PrincipalFrom(r.Context())
		if !p.HasScope(ScopeRefundAny) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+ScopeRefundAny+`"`)
			writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+ScopeRefundAny+" scope")
			return
		}
		o.refund(w, r, uc, p.Subject)
	}))
}

// refund gives the payment back as actor and announces it. The body is {"reason": "<why>"}, required:
// it is logged with the actor, whose subject is also the audit user of the change (the audit trigger
// reads it from the context, the way a message's X-User-ID is carried). A repeat of a refund that
// was made answers 200 with the stored refund and announces it again, so an operator whose notice
// failed (502) repeats the request and Billing is told; consumers tolerate the duplicate.
func (o *operatorRefund) refund(w http.ResponseWriter, r *http.Request, uc ports.UseCase, actor string) {
	var body struct {
		Reason string `json:"reason"`
	}
	if !decode(w, r, &body) {
		return
	}
	reason := strings.TrimSpace(body.Reason)
	if reason == "" || len(reason) > maxReasonLen {
		writeError(w, http.StatusBadRequest, "badRequest", "reason is required and at most 255 characters")
		return
	}
	ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyUserID, actor)
	res, err := uc.RefundBillPayment(ctx, r.PathValue("id"))
	if err != nil {
		if errors.Is(err, domain.ErrRefundDeclined) {
			slog.ErrorContext(ctx, "the payment gateway declined an operator's refund of a bill payment",
				"paymentId", r.PathValue("id"), "actor", actor, "reason", reason, "error", err)
		}
		writeFailure(w, err)
		return
	}
	slog.WarnContext(ctx, "bill payment refunded by an operator", "paymentId", res.Payment.ID, "billingAccountId", res.Payment.AccountID,
		"billId", res.Payment.BillID, "actor", actor, "reason", reason, "result", res.Outcome)
	if err := o.out.Publish(ctx, SagaExchange, rabbitmq.EvtPaymentRefunded, refundedEvent(res.Payment, res.Outcome, res.CustomerID)); err != nil {
		slog.ErrorContext(ctx, "refund stored but evt.payment.refunded was not published", "paymentId", res.Payment.ID, "error", err)
		writeError(w, http.StatusBadGateway, "noticeNotPublished",
			"the payment was refunded but the notice to Billing was not published: repeat the request")
		return
	}
	if res.Outcome == domain.BillAlreadyRefunded {
		w.Header().Set(ReplayedHeader, "true")
	}
	writeJSON(w, http.StatusOK, paymentOf(res.Payment))
}
