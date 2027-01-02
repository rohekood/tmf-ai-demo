import { useNavigate } from 'react-router-dom';
import { useQueryClient } from '@tanstack/react-query';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useCart, useRemoveCartItem } from './api';
import { useOfferings } from '../catalog/api';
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
import { ItemFee, OneTimeFee, PRICING_NOTICE_ID, PricingNotice, TaxBreakdown } from './cartTotals';
import { isPricing } from './cartState';
import { RecommendationsSection } from '../recommendations/RecommendationsSection';

const CART_GONE_MESSAGE =
    'Could not remove the item: your cart no longer exists or has expired. Use Browse Services to start a new cart.';

const isCartGone = (err: unknown): boolean =>
    (err as { response?: { status?: number } } | null)?.response?.status === 404;

export default function CartPage() {
    const navigate = useNavigate();
    const queryClient = useQueryClient();
    const cartId = useCartId();
    const { showToast } = useNotification();

    const { data: cart, isLoading, error, refetch, pricingTimedOut, retryPricing } = useCart(cartId);
    const { mutate: removeItem, isPending: isRemoving } = useRemoveCartItem();
    // A line added from a recommendation has no qualification session to take its name from, so the
    // name comes from the catalog. Only a name lookup: if it fails or is slow the line shows its id.
    const { data: offerings } = useOfferings();
    const offeringNames = new Map((offerings ?? []).map((o) => [o.id, o.name]));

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
                    showToast(saveErrorMessage(err, actionErrorMessage('remove the item', err)), 'error');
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
    const pricing = isPricing(cart);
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
                                        {item.name || offeringNames.get(item.offeringId) || `Offering: ${item.offeringId}`}
                                    </h3>
                                    <p className="cart-item__qty">Quantity: {item.quantity}</p>
                                </div>
                                <div className="row row--gap-lg">
                                    {!pricing && (
                                        <div>
                                            <p className="cart-item__price">
                                                {formatMoney(item.price, item.currency)}
                                            </p>
                                            <ItemFee item={item} />
                                        </div>
                                    )}
                                    <Button
                                        variant="link"
                                        onClick={() => handleRemove(cartId, item.id)}
                                        disabled={isRemoving}
                                        className="btn--danger-text"
                                    >
                                        Remove
                                    </Button>
                                </div>
                            </li>
                        ))}
                    </ul>
                    <div className="card-footer row-between row-wrap">
                        <div>
                            {pricing ? (
                                <PricingNotice timedOut={pricingTimedOut} onRetry={retryPricing} />
                            ) : (
                                <>
                                    <TaxBreakdown cart={cart} />
                                    <p className="cart-total__label">Total per month</p>
                                    <p className="cart-total__amount">
                                        {formatMoney(cart.totalPrice, cart.currency)}
                                    </p>
                                    <OneTimeFee cart={cart} />
                                </>
                            )}
                        </div>
                        <Button variant="primary" size="lg" disabled={pricing} aria-describedby={pricing ? PRICING_NOTICE_ID : undefined} onClick={() => navigate('/order/checkout')}>
                            Proceed to Checkout
                        </Button>
                    </div>
                </div>
            )}
            <RecommendationsSection excludeOfferingIds={(cart?.items ?? []).map((i) => i.offeringId)} />
        </div>
    );
}
