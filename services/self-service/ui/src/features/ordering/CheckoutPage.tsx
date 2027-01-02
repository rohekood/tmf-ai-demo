import React, { Fragment, useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { ShoppingCart } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useCart, useCheckout, usePaymentConfig } from './api';
import { useNotification } from '../../design-system/components/common/Toast';
import { useProvisioning } from '../provisioning/useProvisioning';
import { PageLoader } from '../../design-system/components/common/PageLoader';
import { EmptyState } from '../../components/state/EmptyState';
import { useCartId } from './useCartId';
import { ItemFee, ItemTaxRate, OneTimeFee, PRICING_NOTICE_ID, PricingNotice, TaxBreakdown } from './cartTotals';
import { isPricing } from './cartState';
import { useQualifiedSummary } from './useQualifiedSummary';
import { formatMoney } from '../../lib/format';
import { saveErrorMessage } from '../../lib/saveError';
import { actionErrorMessage } from '../../components/state/variants';
import './ordering.css';
import { Button, ButtonLink } from '../../components/button/Button';
import { DetailSection } from '../../components/DetailSection/DetailSection';
import { creditRefusal, creditRefusalCopy, type CreditRefusal } from './creditRefusal';
import { paymentMethodRefusal } from './paymentRefusal';
import { PaymentMethodSection } from './payment/PaymentMethodSection';
import type { CapturedPaymentMethod } from './payment/types';

export default function CheckoutPage() {
    const navigate = useNavigate();
    // Same source as CartPage/CartBadge: the cart the user filled on the qualify page.
    const cartId = useCartId();

    const { data: cart, isLoading, pricingTimedOut, retryPricing } = useCart(cartId);
    const { mutate: submitCheckout, isPending } = useCheckout();
    // The provisioning gate guarantees a real customer before checkout is reached.
    const { customerId } = useProvisioning();
    const { showToast } = useNotification();

    // The payment method the customer gave to the provider's hosted capture: the provider's token, never card data.
    const [paymentMethod, setPaymentMethod] = useState<CapturedPaymentMethod>();
    // Bumped to start the capture afresh once its token is refused (a token stands for one entry).
    const [captureKey, setCaptureKey] = useState(0);
    const paymentConfig = usePaymentConfig();
    // The credit pre-check's refusal of the last attempt; shown on the page instead of a raw error toast.
    const [refusal, setRefusal] = useState<CreditRefusal>();
    // Reactive to the stored snapshot (hook before the early returns).
    const { groups: qualified, ambiguous } = useQualifiedSummary(cartId, cart?.items);

    if (!cartId) {
        return (
            <div className="page page--narrow">
                <PageHeader title="Checkout" />
                <EmptyState
                    icon={<ShoppingCart size={48} />}
                    title="Your cart is empty."
                    description="Check service availability for an address to add offerings to your cart."
                    action={
                        <ButtonLink variant="primary" to="/order/qualify">
                            Browse Services
                        </ButtonLink>
                    }
                />
            </div>
        );
    }

    if (isLoading) return <PageLoader />;

    const pricing = isPricing(cart);
    // A free cart charges nothing, so it needs no payment method (the BFF and the saga agree).
    const free = !pricing && !!cart?.items.length && cart.totalPrice === 0;
    const needsMethod = !free && !paymentMethod;

    // Defined after the empty-cart guard so cartId is narrowed to a string here.
    const handleCheckout = (e: React.FormEvent) => {
        e.preventDefault();
        // The button is disabled while Pricing answers; this refuses a submit that reaches the form anyway.
        if (pricing) return;
        setRefusal(undefined);
        // Defensive, unreachable through the UI: ProvisioningGate renders this page only once the customer exists.
        // Kept because customerId is typed optional here and a silent no-op submit would be worse than a toast.
        if (!customerId) {
            showToast('Your customer account is not ready yet. Please try again in a moment.', 'error');
            return;
        }
        // Defensive, like the check above: the button is disabled until a method is captured.
        if (needsMethod) {
            showToast('Add a payment method before placing your order.', 'error');
            return;
        }
        submitCheckout(
            {
                cartId,
                customerId,
                ...(free || !paymentMethod ? {} : { paymentDetails: { method: paymentMethod.method, token: paymentMethod.token } })
            },
            {
                onSuccess: (data) => {
                    navigate(`/order/status/${data.sagaId}`);
                },
                onError: (err) => {
                    const refused = creditRefusal(err);
                    if (refused) {
                        setRefusal(refused);
                        return;
                    }
                    if (paymentMethodRefusal(err)) {
                        // The provider's token was not accepted: enter the method again.
                        setPaymentMethod(undefined);
                        setCaptureKey((k) => k + 1);
                    }
                    showToast(saveErrorMessage(err, actionErrorMessage('complete checkout', err)), 'error');
                }
            }
        );
    };

    return (
        <div className="page page--narrow">
            <PageHeader title="Checkout" />

            {refusal && <CreditNotice refusal={refusal} />}

            <div className="checkout-grid">
                <DetailSection title="Payment">
                    <form id="checkout-form" onSubmit={handleCheckout} className="stack-sm">
                        {free ? (
                            <p className="field-hint">Nothing to pay now, so no payment method is needed.</p>
                        ) : (
                            <PaymentMethodSection
                                key={captureKey}
                                config={paymentConfig.data}
                                loading={paymentConfig.isLoading}
                                failed={paymentConfig.isError}
                                onRetry={() => void paymentConfig.refetch()}
                                onChange={setPaymentMethod}
                            />
                        )}
                        {paymentMethod && !free && (
                            <p role="status" className="field-hint">Payment method ready: {paymentMethod.label}.</p>
                        )}
                    </form>
                </DetailSection>

                <DetailSection title="Order Summary" className="checkout-summary">
                    {qualified.map((group) => (
                        <dl key={JSON.stringify(group.address)} className="summary-qualified">
                            <dt>Service address</dt>
                            <dd>{`${group.address.street} ${group.address.number}, ${group.address.zip} ${group.address.city}`}</dd>
                            <dt>Qualified service</dt>
                            <dd>{group.services.join(', ')}</dd>
                        </dl>
                    ))}
                    {ambiguous.length > 0 && (
                        <p className="field-hint summary-qualified-hint">
                            {`Added for more than one address: ${ambiguous.join(', ')}. No address is shown for these.`}
                        </p>
                    )}
                    {cart?.items.map(item => (
                        <Fragment key={item.id}>
                            <div className="summary-row">
                                <span>{item.name || item.offeringId} (x{item.quantity})</span>
                                {!pricing && <span className="summary-item__price">{formatMoney(item.price, item.currency)}</span>}
                            </div>
                            {!pricing && <ItemTaxRate item={item} />}
                            {!pricing && <ItemFee item={item} />}
                        </Fragment>
                    ))}
                    {pricing ? (
                        <PricingNotice timedOut={pricingTimedOut} onRetry={retryPricing} />
                    ) : (
                        <>
                            <TaxBreakdown cart={cart} />
                            <div className="summary-total">
                                <span>Total per month</span>
                                <span>{formatMoney(cart?.totalPrice, cart?.currency)}</span>
                            </div>
                            <OneTimeFee cart={cart} />
                        </>
                    )}
                    <Button
                        variant="primary"
                        block
                        type="submit"
                        form="checkout-form"
                        disabled={isPending || pricing || !cart?.items.length || needsMethod}
                        aria-describedby={pricing ? PRICING_NOTICE_ID : undefined}
                        className="btn--place-order"
                    >
                        {isPending ? 'Processing…' : 'Place Order'}
                    </Button>
                </DetailSection>
            </div>
            {isPending && <PageLoader />}
        </div>
    );
}

function CreditNotice({ refusal }: { refusal: CreditRefusal }) {
    const { title, body, reasons } = creditRefusalCopy(refusal);
    return (
        <div className={`checkout-credit-notice checkout-credit-notice--${refusal.decision}`} role="alert">
            <h2 className="checkout-credit-notice__title">{title}</h2>
            <p>{body}</p>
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
        </div>
    );
}
