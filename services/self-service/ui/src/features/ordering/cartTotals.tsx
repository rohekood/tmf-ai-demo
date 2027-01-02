import { formatMoney } from '../../lib/format';
import { Button } from '../../components/button/Button';
import type { Cart, CartItem } from './types';
import { hasTax, isPricing, percent, rateLabel } from './cartState';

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

/**
 * The one-time install fee as its own block under the monthly figures: net, tax and gross in the fee's
 * own currency. It is not part of the per-month total and is billed with the first bill (the current
 * payment still authorises the recurring total only, so this does not claim the fee was charged).
 * Renders nothing without a fee or while pricing.
 */
export function OneTimeFee({ cart }: { cart: Cart | null | undefined }) {
    const fee = cart?.oneTime;
    if (!cart || !fee || isPricing(cart)) return null;
    return (
        <div className="cart-onetime" data-testid="cart-onetime">
            {fee.netAmount !== undefined && fee.taxAmount !== undefined && (
                <>
                    <div className="summary-row">
                        <span>One-time install fee, net</span>
                        <span data-testid="cart-onetime-net">{formatMoney(fee.netAmount, fee.currency)}</span>
                    </div>
                    <div className="summary-row">
                        <span>{`Tax${percent(fee.taxRate)}`}</span>
                        <span data-testid="cart-onetime-tax">{formatMoney(fee.taxAmount, fee.currency)}</span>
                    </div>
                </>
            )}
            <div className="summary-row cart-onetime__gross">
                <span>One-time install fee</span>
                <span data-testid="cart-onetime-gross">{formatMoney(fee.amount, fee.currency)}</span>
            </div>
            <p className="field-hint cart-onetime__note">One-time install fee — charged with first bill.</p>
        </div>
    );
}

/**
 * An item's own fee, a small line under its monthly price (or alone for a one-time-only line), with the
 * fee's own VAT rate when known, which can differ from the recurring price's; nothing for an item without one.
 */
export function ItemFee({ item }: { item: CartItem }) {
    if (!item.oneTime) return null;
    const rate = rateLabel(item.oneTime.taxRate);
    return (
        <p className="cart-item__fee" data-testid="item-onetime">
            {`+ ${formatMoney(item.oneTime.amount, item.oneTime.currency)} one-time install fee${rate ? `, incl. ${rate} VAT` : ''}`}
        </p>
    );
}

/**
 * An item's own VAT rate under its monthly price, e.g. "incl. 9% VAT". Nothing when the rate is unknown
 * or zero (never "0%"): the cart total's effective rate is informational, taxAmount is authoritative.
 */
export function ItemTaxRate({ item }: { item: CartItem }) {
    const label = rateLabel(item.taxRate);
    if (!label) return null;
    return (
        <p className="cart-item__fee" data-testid="item-taxrate">
            {`incl. ${label} VAT`}
        </p>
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
