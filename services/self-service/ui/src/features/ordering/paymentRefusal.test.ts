import { describe, it, expect } from 'vitest';
import { paymentMethodRefusal } from './paymentRefusal';

describe('paymentMethodRefusal', () => {
    it.each(['PAYMENT_METHOD_REQUIRED', 'PAYMENT_METHOD_INVALID'])('reads %s from the BFF refusal', (code) => {
        expect(paymentMethodRefusal({ response: { status: 422, data: { code, error: 'x' } } })).toBe(code);
    });

    it.each([
        ['another code', { response: { data: { code: 'CUSTOMER_MISMATCH' } } }],
        ['a credit refusal', { response: { data: { decision: 'declined' } } }],
        ['no body', { response: {} }],
        ['no response', new Error('network')],
        ['null', null],
        ['a non-string code', { response: { data: { code: 7 } } }],
    ])('is undefined for %s', (_name, err) => {
        expect(paymentMethodRefusal(err)).toBeUndefined();
    });
});
