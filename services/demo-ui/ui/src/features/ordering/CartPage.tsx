import { useNavigate } from 'react-router-dom';
import { useQueryClient } from '@tanstack/react-query';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useCart, useRemoveCartItem } from './api';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { EmptyState } from '../../components/state/EmptyState';
import { ShoppingCart } from 'lucide-react';
import { useCartId } from './useCartId';
import { formatMoney } from '../../lib/format';
import { useNotification } from '../../design-system/components/common/Toast';
import { saveErrorMessage } from '../../lib/saveError';
import { actionErrorMessage } from '../../components/state/variants';
import './ordering.css';
import { Button, ButtonLink } from '../../components/button/Button';

const CART_GONE_MESSAGE =
    'Could not remove the item: your cart no longer exists or has expired. Use Browse Services to start a new cart.';

const isCartGone = (err: unknown): boolean =>
    (err as { response?: { status?: number } } | null)?.response?.status === 404;

// The BFF ends its failure reason with "Reference: <correlation id>" for support; no other page shows a raw id
// (load and action errors are friendly text only, see variants.ts), so the toast drops it. The id stays in the
// response body's correlationId and in the Debug console.
const withoutReference = (reason: string): string => reason.replace(/\s*Reference:\s*[0-9a-f-]{36}\s*$/i, '');

export default function CartPage() {
    const navigate = useNavigate();
    const queryClient = useQueryClient();
    const cartId = useCartId();
    const { showToast } = useNotification();

    const { data: cart, isLoading, error, refetch } = useCart(cartId);
    const { mutate: removeItem, isPending: isRemoving } = useRemoveCartItem();

    const handleRemove = (id: string, itemId: string) => {
        removeItem(
            { cartId: id, itemId },
            {
                onSuccess: () => {
                    queryClient.invalidateQueries({ queryKey: ['cart', id] });
                },
                // The BFF answers 404 only for an unknown cart (removing an absent item succeeds) and
                // 504 when the cart service does not reply; without this the click would fail silently.
                onError: (err) => {
                    if (isCartGone(err)) {
                        // The BFF's own body is the terse "cart not found", so the CartPage text wins.
                        // Refetch: GET of an unknown cart is null, so the stale lines give way to the empty state.
                        showToast(CART_GONE_MESSAGE, 'error');
                        queryClient.invalidateQueries({ queryKey: ['cart', id] });
                        return;
                    }
                    showToast(withoutReference(saveErrorMessage(err, actionErrorMessage('remove the item', err))), 'error');
                },
            }
        );
    };

    if (isLoading) return <div className="page"><LoadingState subject="cart" /></div>;
    if (error) {
        return (
            <div className="page page--narrow">
                <ErrorState subject="cart" error={error} onRetry={() => void refetch()}>
                    <ButtonLink variant="link" to="/order/qualify">Check Availability</ButtonLink>
                </ErrorState>
            </div>
        );
    }

    // Items only render once a cart has loaded, which requires a cartId: narrowing it here
    // lets the compiler enforce that for handleRemove.
    const isEmpty = !cartId || !cart || !cart.items || cart.items.length === 0;

    return (
        <div className="page page--narrow">
            <PageHeader title="Shopping Cart" subtitle="Review your selected services." />

            {isEmpty ? (
                <EmptyState
                    icon={<ShoppingCart size={48} />}
                    title="Your cart is empty."
                    description="Check service availability for an address to add offerings to your cart."
                    action={
                        <Button variant="primary" onClick={() => navigate('/order/qualify')}>
                            Browse Services
                        </Button>
                    }
                />
            ) : (
                <div className="card card--flush">
                    <ul className="data-list">
                        {cart.items.map((item) => (
                            <li key={item.id}>
                                <div>
                                    <h3 className="cart-item__name">
                                        {item.name || `Offering: ${item.offeringId}`}
                                    </h3>
                                    <p className="cart-item__qty">Quantity: {item.quantity}</p>
                                </div>
                                <div className="row" style={{ gap: '1.5rem' }}>
                                    <p className="cart-item__price">
                                        {formatMoney(item.price, item.currency)}
                                    </p>
                                    <Button
                                        variant="link"
                                        onClick={() => handleRemove(cartId, item.id)}
                                        disabled={isRemoving}
                                        style={{ color: 'var(--danger-text)' }}
                                    >
                                        Remove
                                    </Button>
                                </div>
                            </li>
                        ))}
                    </ul>
                    <div className="card-footer row-between row-wrap">
                        <div>
                            <p className="cart-total__label">Total</p>
                            <p className="cart-total__amount">
                                {formatMoney(cart.totalPrice, cart.currency)}
                            </p>
                        </div>
                        <Button variant="primary" size="lg" onClick={() => navigate('/order/checkout')}>
                            Proceed to Checkout
                        </Button>
                    </div>
                </div>
            )}
        </div>
    );
}
