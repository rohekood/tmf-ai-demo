import React, { useState } from 'react';
import { useNavigate } from 'react-router-dom';
import { ShoppingCart } from 'lucide-react';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useCart, useCheckout } from './api';
import { useNotification } from '../../design-system/components/common/Toast';
import { useProvisioning } from '../provisioning/useProvisioning';
import { PageLoader } from '../../design-system/components/common/PageLoader';
import { EmptyState } from '../../components/state/EmptyState';
import { CART_ID_KEY } from './storage';
import './ordering.css';
import { Button, ButtonLink } from '../../components/button/Button';

export default function CheckoutPage() {
    const navigate = useNavigate();
    // Same source as CartPage/CartBadge: the cart the user filled on the qualify page.
    const cartId = localStorage.getItem(CART_ID_KEY) || undefined;

    const { data: cart, isLoading } = useCart(cartId);
    const { mutate: submitCheckout, isPending } = useCheckout();
    // The provisioning gate guarantees a real customer before checkout is reached.
    const { customerId } = useProvisioning();
    const { showToast } = useNotification();

    const [paymentMethod, setPaymentMethod] = useState('credit_card');

    const handleCheckout = (e: React.FormEvent) => {
        e.preventDefault();
        if (!customerId) {
            showToast('Your customer account is not ready yet. Please try again in a moment.', 'error');
            return;
        }
        submitCheckout(
            {
                // Unreachable without a cart id: the empty-cart state has no checkout form.
                cartId: cartId!,
                customerId,
                paymentDetails: {
                    method: paymentMethod,
                    token: 'tok_visa_demo'
                }
            },
            {
                onSuccess: (data) => {
                    navigate(`/order/status/${data.sagaId}`);
                },
                onError: (err) => {
                    showToast('Checkout failed: ' + err.message, 'error');
                }
            }
        );
    };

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

    return (
        <div className="page page--narrow">
            <PageHeader title="Checkout" />

            <div className="checkout-grid">
                <div className="card">
                    <h2 className="section-title" style={{ marginBottom: '1rem' }}>Payment Method</h2>
                    <form id="checkout-form" onSubmit={handleCheckout} className="stack-sm">
                        <label className="checkbox-row">
                            <input
                                type="radio"
                                name="payment"
                                value="credit_card"
                                checked={paymentMethod === 'credit_card'}
                                onChange={(e) => setPaymentMethod(e.target.value)}
                            />
                            <span>Credit Card</span>
                        </label>
                        <label className="checkbox-row">
                            <input
                                type="radio"
                                name="payment"
                                value="paypal"
                                checked={paymentMethod === 'paypal'}
                                onChange={(e) => setPaymentMethod(e.target.value)}
                            />
                            <span>PayPal</span>
                        </label>
                    </form>
                </div>

                <div className="card checkout-summary">
                    <h2 className="section-title" style={{ marginBottom: '1rem' }}>Order Summary</h2>
                    {cart?.items.map(item => (
                        <div key={item.id} className="summary-row">
                            <span>{item.name || item.offeringId} (x{item.quantity})</span>
                            <span style={{ color: 'var(--text)', fontWeight: 600 }}>{item.price} {item.currency}</span>
                        </div>
                    ))}
                    <div className="summary-total">
                        <span>Total</span>
                        <span>{cart?.totalPrice} {cart?.currency}</span>
                    </div>
                    <Button
                        variant="primary"
                        block
                        type="submit"
                        form="checkout-form"
                        disabled={isPending || !cart?.items.length}
                        style={{ marginTop: '1.25rem' }}
                    >
                        {isPending ? 'Processing…' : 'Place Order'}
                    </Button>
                </div>
            </div>
            {isPending && <PageLoader />}
        </div>
    );
}
