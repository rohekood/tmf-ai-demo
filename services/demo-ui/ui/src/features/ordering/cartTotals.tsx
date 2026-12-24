import { formatMoney } from '../../lib/format';
import type { Cart } from './types';
import { hasTax, isPricing, percent } from './cartState';

/** Net and tax rows above the gross total; renders nothing without tax or while pricing. */
export function TaxBreakdown({ cart }: { cart: Cart | null | undefined }) {
    if (!cart || isPricing(cart) || !hasTax(cart)) return null;
    return (
        <div className="cart-breakdown">
            <div className="summary-row">
                <span>Net</span>
                <span data-testid="cart-net">{formatMoney(cart.netAmount, cart.currency)}</span>
            </div>
            <div className="summary-row">
                <span>{`Tax${percent(cart.taxRate)}`}</span>
                <span data-testid="cart-tax">{formatMoney(cart.taxAmount, cart.currency)}</span>
            </div>
        </div>
    );
}

/** Shown in place of the amounts while the cart is being priced. */
export function PricingNotice() {
    return (
        <p className="field-hint cart-pricing" role="status">
            Pricing your cart… The total will appear in a moment.
        </p>
    );
}
