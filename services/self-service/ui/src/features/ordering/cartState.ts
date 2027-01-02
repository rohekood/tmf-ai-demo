import type { Cart } from './types';

/** True while the cart service waits for Pricing's answer: its amounts are not final and must not be shown or paid. */
export const isPricing = (cart: Cart | null | undefined): boolean => cart?.status === 'Pricing';

/**
 * The tax is shown only when the cart reports a positive tax amount. Inline pricing (the default)
 * sends tax 0 and net equal to the total, and a reply may omit the fields: then there is nothing
 * to explain, so the net and tax rows are hidden and only the total shows.
 */
export const hasTax = (cart: Cart | null | undefined): boolean =>
    !!cart && cart.taxAmount !== undefined && cart.taxAmount > 0 && cart.netAmount !== undefined;

/** A rate fraction as plain text, e.g. 0.09 is "9%"; empty when the rate is unknown or zero (never "0%"). */
export const rateLabel = (rate: number | undefined): string =>
    rate !== undefined && rate > 0 ? `${Number((rate * 100).toFixed(2))}%` : '';

export const percent = (rate: number | undefined): string => {
    const label = rateLabel(rate);
    return label ? ` (${label})` : '';
};
