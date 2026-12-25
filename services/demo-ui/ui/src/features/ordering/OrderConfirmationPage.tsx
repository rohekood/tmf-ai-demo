import { useLocation, useParams } from 'react-router-dom';
import './ordering.css';
import { ButtonLink } from '../../components/button/Button';
import { formatMoney } from '../../lib/format';
import { useCart } from './api';
import { ItemFee, OneTimeFee, TaxBreakdown } from './cartTotals';

export default function OrderConfirmationPage() {
    const { orderId } = useParams<{ orderId: string }>();
    // The status page passes the cart the order was placed from; a reload keeps it (history state),
    // a direct visit has none and shows the order id alone.
    const cartId = (useLocation().state as { cartId?: string } | null)?.cartId;
    const { data: cart } = useCart(cartId);

    return (
        <div className="page page--narrow confirm">
            <div className="confirm__check">✓</div>
            <h1 className="page-title page-title--lg">Order Confirmed!</h1>
            <p className="page-subtitle page-subtitle--lg">Thank you for your purchase.</p>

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

            <div className="pt-4">
                <ButtonLink variant="link" to="/order/qualify">Check availability for another address</ButtonLink>
            </div>
        </div>
    );
}
