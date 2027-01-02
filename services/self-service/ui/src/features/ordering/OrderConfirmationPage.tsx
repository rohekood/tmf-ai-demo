import { useEffect, useRef } from 'react';
import { useParams } from 'react-router-dom';
import './ordering.css';
import { ButtonLink } from '../../components/button/Button';
import { formatMoney } from '../../lib/format';
import { useOrder } from './api';
import { ItemFee, ItemTaxRate, OneTimeFee, TaxBreakdown } from './cartTotals';
import InstallationStep from './InstallationStep';
import CancelOrderSection from './CancelOrderSection';
import { canOfferCancel } from './orderCancellable';

const ORDER_SUMMARY_UNAVAILABLE =
    'The order summary is not available right now. Your order is placed; keep the order ID above.';

export default function OrderConfirmationPage() {
    const { orderId } = useParams<{ orderId: string }>();
    // What was ordered comes from the TMF622 productOrder (owner-checked by the BFF), not from the
    // cart: the cart expires after 24h, the order is always there, so a reload or a later visit
    // still shows the summary.
    const { data: cart, isError, isLoading } = useOrder(orderId);
    // One polite live region (role=status implies aria-live=polite), in the DOM from the first render, so a screen reader announces its
    // text changes (loading, then the unavailable note) once each; it is empty when there is nothing to say.
    const cancelled = cart?.state === 'cancelled';
    // Cancelling removes the cancel button the focus was on: move it to the heading that says what happened.
    const headingRef = useRef<HTMLHeadingElement>(null);
    const wasCancelled = useRef(cancelled);
    useEffect(() => {
        if (cancelled && !wasCancelled.current) headingRef.current?.focus();
        wasCancelled.current = cancelled;
    }, [cancelled]);
    const status = isLoading
        ? 'Loading your order summary…'
        : isError ? ORDER_SUMMARY_UNAVAILABLE : '';

    return (
        <div className="page page--narrow confirm">
            {!cancelled && <div className="confirm__check">✓</div>}
            <h1 className="page-title page-title--lg" tabIndex={-1} ref={headingRef}>
                {cancelled ? 'Order cancelled' : 'Order Confirmed!'}
            </h1>
            <p className="page-subtitle page-subtitle--lg">
                {cancelled ? 'This order has been cancelled.' : 'Thank you for your purchase.'}
            </p>
            {cancelled && (
                <div className="alert alert-info alert--stacked" role="status" data-testid="order-cancelled">
                    Your order was cancelled. The payment taken at checkout for this order is refunded in full to the payment method it was taken from.
                </div>
            )}

            <div className="card confirm__id-card">
                <p className="muted confirm__label">Your Order ID is</p>
                <p className="confirm__id">{orderId}</p>
            </div>

            {cart && cart.items.length > 0 && (
                <div className="card confirm__summary" data-testid="order-summary">
                    {cart.items.map((item) => (
                        <div key={item.id}>
                            <div className="summary-row">
                                <span>{item.name || item.offeringId} (x{item.quantity})</span>
                                <span>{formatMoney(item.price, item.currency)}</span>
                            </div>
                            <ItemTaxRate item={item} />
                            <ItemFee item={item} />
                        </div>
                    ))}
                    <TaxBreakdown cart={cart} />
                    <div className="summary-total">
                        <span>Total per month</span>
                        <span>{formatMoney(cart.totalPrice, cart.currency)}</span>
                    </div>
                    <OneTimeFee cart={cart} />
                </div>
            )}

            <p className="field-hint" role="status" data-testid="order-summary-status">
                {status}
            </p>

            {orderId && cart && canOfferCancel(cart.state) && <CancelOrderSection orderId={orderId} />}

            {orderId && !cancelled && <InstallationStep orderId={orderId} />}

            <div className="pt-4">
                <ButtonLink variant="link" to="/order/qualify">Check availability for another address</ButtonLink>
            </div>
        </div>
    );
}
