import { useEffect, type ReactNode } from 'react';
import { useParams, useNavigate } from 'react-router-dom';
import { useSagaStatus } from './api';
import { StatusBadge } from '../../components/StatusBadge/StatusBadge';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { clearCartId, getCartId, removeQualifiedService } from './storage';
import { useEventsWebSocket } from '../events/useEventsWebSocket';
import OrderStepTracker from './OrderStepTracker';
import './ordering.css';
import { ButtonLink } from '../../components/button/Button';
import { creditReasonLines } from './creditRefusal';

// Danger alert for a terminal saga status, with the way back to the cart. role="alert" so
// assistive tech announces a terminal failure the moment it appears.
function TerminalAlert({ title, children }: { title: string; children?: ReactNode }) {
    return (
        <div className="alert alert-danger alert--stacked" role="alert">
            <p className="fw-700">{title}</p>
            {children}
            <ButtonLink variant="link" to="/order/cart" className="btn--link-inherit">
                Modify Cart
            </ButtonLink>
        </div>
    );
}

// A referred checkout's order is held until an operator decides (docs/design/04_order_capture_saga.md s.7):
// say so, why, and which order it is. It reuses the checkout's credit notice styling; role="status" because
// being held is not a failure.
function UnderReviewNotice({ reasons, orderId }: { reasons: string[]; orderId?: string }) {
    return (
        <div className="checkout-credit-notice checkout-credit-notice--referred" role="status">
            <h2 className="checkout-credit-notice__title">Your order is under review</h2>
            <p>
                We need to review your account before this order can go ahead. Nothing has been reserved or charged
                yet. This page updates as soon as the review is decided, and you can leave it and come back.
            </p>
            {reasons.length > 0 && (
                <>
                    <p>Why:</p>
                    <ul>
                        {reasons.map((r) => (
                            <li key={r}>{r.charAt(0).toUpperCase() + r.slice(1)}</li>
                        ))}
                    </ul>
                </>
            )}
            {orderId && <p className="mono">Order ID: {orderId}</p>}
        </div>
    );
}

const NO_CHARGE_FIGURED_OUT =
    'We could not work out what to charge for this order, so it was cancelled and the reservation released. Nothing was charged. Review your cart, then try again.';

/**
 * Customer wording per payment decline code (the saga's `declineReason`, docs/interfaces/saga.json). Only the
 * code picks the text: nothing from the provider is shown (no account ids, limits or internal names). A code
 * that is missing or not listed (an old saga, a new provider code, IdempotencyKeyReused, InvalidRequest) gets
 * the generic payment text. A decline captures nothing, so every text says nothing was charged.
 */
const DECLINE_TEXT = new Map<string, { title: string; body: string }>(Object.entries({
    AmountAboveThreshold: {
        title: 'Your payment could not be completed',
        body: 'This order is above what we can take as a single payment, so it was cancelled and the reservation released. Nothing was charged. Review your cart, then try again or contact support.',
    },
    PaymentMethodDeclined: {
        title: 'Your payment method was declined',
        body: 'Your payment method did not accept the payment, so the order was cancelled and the reservation released. Nothing was charged. Try another payment method.',
    },
    BillingAccountNotFound: {
        title: 'We could not find a billing account',
        body: 'There is no billing account to take payment from, so the order was cancelled and the reservation released. Nothing was charged. Contact support to set up billing, then try again.',
    },
    BillingAccountNotActive: {
        title: 'Your billing account is not active',
        body: 'We cannot take payment from your billing account right now, so the order was cancelled and the reservation released. Nothing was charged. Contact support, then try again.',
    },
    InvalidAmount: {
        title: 'We could not process your order',
        body: NO_CHARGE_FIGURED_OUT,
    },
    SagaVoided: {
        title: 'Your order had already been cancelled',
        body: 'This order was cancelled before the payment was processed, so nothing was charged. Check your orders before trying again.',
    },
}));

const GENERIC_DECLINE_TEXT = {
    title: 'Your payment could not be completed',
    body: 'We could not take payment for this order, so it was cancelled and the reservation released. Nothing was charged. Check your payment details, then try again.',
};

/**
 * A saga whose payment was never attempted ends PAYMENT_NOT_ATTEMPTED. The usual cause is an unusable cart
 * total; one that carried no usable payment method (declineReason PaymentMethodMissing / PaymentMethodInvalid,
 * which the shop's own checkout prevents) says to add the method again. Nothing was charged either way.
 */
const NOT_ATTEMPTED_TEXT = new Map<string, { title: string; body: string }>(Object.entries({
    PaymentMethodMissing: {
        title: 'We did not receive a payment method',
        body: 'No payment method came with this order, so it was cancelled and the reservation released. Nothing was charged. Go back to checkout, add a payment method, then try again.',
    },
    PaymentMethodInvalid: {
        title: 'We could not use your payment method',
        body: 'The payment method that came with this order was not accepted, so it was cancelled and the reservation released. Nothing was charged. Go back to checkout, add it again, then try again.',
    },
}));

function PaymentNotAttemptedAlert({ declineReason }: { declineReason?: string }) {
    const text = NOT_ATTEMPTED_TEXT.get(declineReason ?? '') ?? { title: 'We could not process your order', body: NO_CHARGE_FIGURED_OUT };
    return (
        <TerminalAlert title={text.title}>
            <p>{text.body}</p>
        </TerminalAlert>
    );
}

function PaymentDeclinedAlert({ declineReason }: { declineReason?: string }) {
    const text = DECLINE_TEXT.get(declineReason ?? '') ?? GENERIC_DECLINE_TEXT;
    return (
        <TerminalAlert title={text.title}>
            <p>{text.body}</p>
        </TerminalAlert>
    );
}

export default function OrderStatusPage() {
    const { sagaId } = useParams<{ sagaId: string }>();
    const navigate = useNavigate();

    const { data: statusData, isLoading, error, failureReason, refetch } = useSagaStatus(sagaId);

    // Live updates for logged-in users: an event of this page's saga (payload sagaId, as carried
    // by evt.order.saga.status.changed) on the user's /ws/events stream refetches the saga status
    // at once; events of the user's other orders or topics are ignored (no refetch storms). Polling (useSagaStatus) stays on as the fallback, and is the only
    // mechanism for anonymous users, for whom the hook never connects.
    const { events } = useEventsWebSocket();
    const latestEvent = events.find((e) => e.sagaId === sagaId);
    useEffect(() => {
        if (latestEvent) void refetch();
    }, [latestEvent, refetch]);

    // A fulfilled cart must not be re-ordered: POCV accepts a new saga for a cart once its
    // saga is COMPLETED, so forget the stored cart id (only if it is still this saga's cart,
    // not a newer one). FAILED / TIMED_OUT keep it so "Modify Cart" still shows the items.
    const completedCartId = statusData?.status === 'COMPLETED' ? statusData.cartId : undefined;
    useEffect(() => {
        if (completedCartId) removeQualifiedService(completedCartId);
        if (completedCartId && getCartId() === completedCartId) {
            clearCartId();
        }
    }, [completedCartId]);

    useEffect(() => {
        if (statusData?.status === 'COMPLETED' && statusData.orderId) {
            // Wait 2 seconds to show the completed state, then redirect
            const t = setTimeout(() => {
                navigate(`/order/confirmation/${statusData.orderId}`);
            }, 2000);
            return () => clearTimeout(t);
        }
    }, [statusData, navigate]);


    // The BFF accepts the checkout before POCV has created the saga, so the first polls
    // 404 and are retried (api.ts); say so instead of showing a blank loader.
    const notRegisteredYet =
        (failureReason as { response?: { status?: number } } | null | undefined)?.response?.status === 404;
    if (isLoading && !statusData) {
        return notRegisteredYet ? (
            <div className="page page--narrow">
                <div className="alert alert-info" role="status">Waiting for order to be registered</div>
            </div>
        ) : (
            <div className="page"><LoadingState subject="order status" /></div>
        );
    }

    if (error) {
        return (
            <div className="page page--narrow">
                <ErrorState subject="order status" error={error as Error} mapNotFound={false} onRetry={() => void refetch()}>
                    <ButtonLink variant="link" to="/order/cart">Back to Cart</ButtonLink>
                </ErrorState>
            </div>
        );
    }

    // TMF622 ProductOrder state "held" is distinct from "inProgress": nothing is being processed until the review is
    // decided, so a held order gets its own heading and no step tracker (every step would read as an empty circle).
    const held = statusData?.status === 'HELD';
    return (
        <div className="page page--narrow">
            <div className="text-center">
                <h1 className="page-title">{held ? 'Order Under Review' : 'Processing Order'}</h1>
                <p className="page-subtitle mono">Saga ID: {sagaId}</p>
                {statusData?.status && (
                    <StatusBadge status={statusData.status} tone={statusData.status === 'HELD' ? 'warning' : undefined} />
                )}
            </div>

            <div className="card">
                {!held && <OrderStepTracker sagaStatus={statusData?.status} currentStep={statusData?.currentStep} />}

                {statusData?.status === 'HELD' && (
                    <UnderReviewNotice
                        reasons={creditReasonLines(statusData.payload?.creditReferral?.reasons ?? [])}
                        orderId={statusData.orderId}
                    />
                )}

                {statusData?.status === 'COMPENSATING' && (
                    <div className="alert alert-warning alert--stacked" role="status">
                        Order processing failed; rolling back the reservation.
                    </div>
                )}

                {statusData?.status === 'TIMED_OUT' && (
                    <TerminalAlert title="Order timed out">
                        <p>We could not confirm your order in time. Check your orders before trying again, then review your cart if you need to retry.</p>
                    </TerminalAlert>
                )}

                {statusData?.status === 'FAILED' && (
                    statusData.failureReason === 'CREDIT_REVIEW_REJECTED' ? (
                        <TerminalAlert title="Your order was not approved">
                            <p>After reviewing your account we could not approve this order. Nothing was reserved or charged.</p>
                        </TerminalAlert>
                    ) : statusData.failureReason === 'CREDIT_REVIEW_CONFLICT' ? (
                        <TerminalAlert title="Your order is no longer under review">
                            <p>The order was cancelled or already decided while it waited for review, so there is nothing left to approve. Nothing was reserved or charged. Check your orders before trying again.</p>
                        </TerminalAlert>
                    ) : statusData.failureReason === 'INVENTORY_UNAVAILABLE' ? (
                        <TerminalAlert title="An item in your order is not available">
                            <p>We could not reserve everything in your order. Nothing was charged. Review your cart, then try again.</p>
                        </TerminalAlert>
                    ) : statusData.failureReason === 'PAYMENT_FAILED' ? (
                        <PaymentDeclinedAlert declineReason={statusData.declineReason} />
                    ) : statusData.failureReason === 'PAYMENT_NOT_ATTEMPTED' ? (
                        <PaymentNotAttemptedAlert declineReason={statusData.declineReason} />
                    ) : (
                        <TerminalAlert title="Order processing failed" />
                    )
                )}
            </div>
        </div>
    );
}
