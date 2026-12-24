import { formatMoney } from '../../lib/format';
import { Button } from '../../components/button/Button';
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

/** The id the disabled checkout buttons point at with aria-describedby. */
export const PRICING_NOTICE_ID = 'cart-pricing-notice';

/**
 * Shown in place of the amounts while the cart is being priced. Once the poll gave up (`timedOut`)
 * it says so and offers Retry; the Retry sits outside the status text so the buttons' description
 * stays the sentence.
 */
export function PricingNotice({ timedOut = false, onRetry }: { timedOut?: boolean; onRetry?: () => void }) {
    return (
        <>
            <p id={PRICING_NOTICE_ID} className="field-hint cart-pricing" role="status">
                {timedOut
                    ? 'Pricing is taking longer than expected. Your total is not available yet.'
                    : 'Pricing your cart… The total will appear in a moment.'}
            </p>
            {timedOut && <Button variant="secondary" size="sm" onClick={onRetry}>Retry</Button>}
        </>
    );
}
