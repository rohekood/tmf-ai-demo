/**
 * The credit pre-check of the checkout (BFF credit_precheck.go) refuses a declined checkout with a 422 whose body
 * carries the Credit Check decision ("declined") and its reason codes. This turns that body into copy the checkout
 * page shows in place of the raw error toast. A referred checkout is not refused: its order is held for review and
 * the order status page shows it (OrderStatusPage). Reason codes are Credit Check's stable codes
 * (services/credit-check/internal/core/domain/credit.go).
 */
export type CreditRefusal = { decision: 'declined'; reasons: string[] };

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
    BUREAU_UNAVAILABLE: 'we could not reach the credit agency to complete the check',
};

/** Friendly text for one reason code; an unknown (newer) code is shown as a generic phrase, never as the raw code. */
export const creditReasonText = (code: string): string =>
    REASON_COPY[code] ?? 'a rule of our credit policy applies to this order';

/** The reasons as the customer reads them: in-favour codes dropped, each code in plain words, duplicates removed. */
export const creditReasonLines = (codes: readonly string[]): string[] =>
    Array.from(new Set(codes.filter((c) => !IN_FAVOUR.has(c)).map(creditReasonText)));

/** The refusal in the error of a failed checkout, or undefined when the failure is anything else. */
export function creditRefusal(err: unknown): CreditRefusal | undefined {
    const data = (err as { response?: { data?: unknown } } | null)?.response?.data as
        | { decision?: unknown; reasons?: unknown }
        | undefined;
    if (data?.decision !== 'declined') return undefined;
    const reasons = Array.isArray(data.reasons) ? data.reasons.filter((r): r is string => typeof r === 'string') : [];
    return { decision: data.decision, reasons };
}

/** Title and body of the checkout notice for a refusal. */
export function creditRefusalCopy(refusal: CreditRefusal): { title: string; body: string; reasons: string[] } {
    return {
        title: 'We could not place this order',
        body: 'Your order was declined by our credit check. You have not been charged and your cart is kept.',
        reasons: creditReasonLines(refusal.reasons),
    };
}
