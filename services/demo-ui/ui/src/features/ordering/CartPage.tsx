import { Link, useNavigate } from 'react-router-dom';
import { useQueryClient } from '@tanstack/react-query';
import { PageHeader } from '../../components/PageHeader/PageHeader';
import { useCart, useRemoveCartItem } from './api';
import { LoadingState } from '../../components/state/LoadingState';
import { ErrorState } from '../../components/state/ErrorState';
import { EmptyState } from '../../components/state/EmptyState';
import { ShoppingCart } from 'lucide-react';
import { CART_ID_KEY } from './storage';
import './ordering.css';

export default function CartPage() {
    const navigate = useNavigate();
    const queryClient = useQueryClient();
    const cartId = localStorage.getItem(CART_ID_KEY) || undefined;

    const { data: cart, isLoading, error, refetch } = useCart(cartId);
    const { mutate: removeItem, isPending: isRemoving } = useRemoveCartItem();

    const handleRemove = (id: string, itemId: string) => {
        removeItem(
            { cartId: id, itemId },
            {
                onSuccess: () => {
                    queryClient.invalidateQueries({ queryKey: ['cart', id] });
                }
            }
        );
    };

    if (isLoading) return <div className="page"><LoadingState subject="cart" /></div>;
    if (error) {
        return (
            <div className="page page--narrow">
                <ErrorState subject="cart" error={error} onRetry={() => void refetch()}>
                    <Link to="/order/qualify" className="btn-link">Check Availability</Link>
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
                        <button onClick={() => navigate('/order/qualify')} className="btn btn-primary">
                            Browse Services
                        </button>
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
                                        {item.price} {item.currency}
                                    </p>
                                    <button
                                        onClick={() => handleRemove(cartId, item.id)}
                                        disabled={isRemoving}
                                        className="btn-link"
                                        style={{ color: 'var(--danger)' }}
                                    >
                                        Remove
                                    </button>
                                </div>
                            </li>
                        ))}
                    </ul>
                    <div className="card-footer row-between">
                        <div>
                            <p className="cart-total__label">Total</p>
                            <p className="cart-total__amount">
                                {cart.totalPrice} {cart.currency}
                            </p>
                        </div>
                        <button onClick={() => navigate('/order/checkout')} className="btn btn-primary btn--lg">
                            Proceed to Checkout
                        </button>
                    </div>
                </div>
            )}
        </div>
    );
}
