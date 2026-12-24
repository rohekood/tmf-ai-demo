/**
 * The credit pre-check of the checkout (BFF credit_precheck.go) refuses a checkout with a 422 whose body carries
 * the Credit Check decision ("declined" or "referred") and its reason codes. This turns that body into copy the
 * checkout page shows in place of the raw error toast. Reason codes are Credit Check's stable codes
 * (services/credit-check/internal/core/domain/credit.go).
 */
export type CreditRefusal = { decision: 'declined' | 'referred'; reasons: string[] };

/**
 * Codes that count in the customer's favour and are never a cause of a refusal: TENURE_12M / TENURE_24M are score
 * bonuses (account at least 12 / 24 months old) and EXEMPT_CUSTOMER never refuses. They are not listed as reasons.
 */
const IN_FAVOUR = new Set(['TENURE_12M', 'TENURE_24M', 'EXEMPT_CUSTOMER']);

const REASON_COPY: Record<string, string> = {
    PRIOR_DEFAULTS: 'there are missed payments on your account in the last 24 months',
    ARREARS: 'there is an outstanding balance on your account',
    ARREARS_LIMIT_EXCEEDED: 'your outstanding balance is above the allowed limit',
    HIGH_MONTHLY_COMMITMENT: 'the monthly amount of this order is high for your account',
};

/** Friendly text for one reason code; an unknown (newer) code is shown as a generic phrase, never as the raw code. */
export const creditReasonText = (code: string): string =>
    REASON_COPY[code] ?? 'a rule of our credit policy applies to this order';

/** The refusal in the error of a failed checkout, or undefined when the failure is anything else. */
export function creditRefusal(err: unknown): CreditRefusal | undefined {
    const data = (err as { response?: { data?: unknown } } | null)?.response?.data as
        | { decision?: unknown; reasons?: unknown }
        | undefined;
    if (data?.decision !== 'declined' && data?.decision !== 'referred') return undefined;
    const reasons = Array.isArray(data.reasons) ? data.reasons.filter((r): r is string => typeof r === 'string') : [];
    return { decision: data.decision, reasons };
}

/** Title and body of the checkout notice for a refusal. */
export function creditRefusalCopy(refusal: CreditRefusal): { title: string; body: string; reasons: string[] } {
    const reasons = Array.from(new Set(refusal.reasons.filter((c) => !IN_FAVOUR.has(c)).map(creditReasonText)));
    if (refusal.decision === 'referred') {
        return {
            title: 'Your order is under review',
            body: 'We need to review your account before this order can be placed. You have not been charged and your cart is kept.',
            reasons,
        };
    }
    return {
        title: 'We could not place this order',
        body: 'Your order was declined by our credit check. You have not been charged and your cart is kept.',
        reasons,
    };
}
