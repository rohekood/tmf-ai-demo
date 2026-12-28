/**
 * The BFF refuses a checkout whose payment method token is missing or not a provider token (422, codes
 * PAYMENT_METHOD_REQUIRED / PAYMENT_METHOD_INVALID, BFF payment_method.go). The token that was sent is then
 * of no use, so the page asks for the method again. The code, or undefined for any other failure.
 */
export type PaymentMethodRefusal = 'PAYMENT_METHOD_REQUIRED' | 'PAYMENT_METHOD_INVALID';

export function paymentMethodRefusal(err: unknown): PaymentMethodRefusal | undefined {
    const code = (err as { response?: { data?: { code?: unknown } } } | null)?.response?.data?.code;
    return code === 'PAYMENT_METHOD_REQUIRED' || code === 'PAYMENT_METHOD_INVALID' ? code : undefined;
}
