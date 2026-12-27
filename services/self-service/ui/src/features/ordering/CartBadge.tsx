import { useCart } from './api';
import { useCartId } from './useCartId';
import './ordering.css';

export function CartBadge() {
    const cartId = useCartId();
    const { data: cart } = useCart(cartId);

    const itemCount = cart?.items?.length ?? 0;

    if (itemCount === 0) return null;

    return (
        <span
            className="cart-badge"
            aria-label={`${itemCount} item${itemCount !== 1 ? 's' : ''} in cart`}
        >
            {itemCount}
        </span>
    );
}
