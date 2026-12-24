import { describe, it, expect } from 'vitest';
import { creditReasonText, creditRefusal, creditRefusalCopy } from './creditRefusal';

const err = (data: unknown) => ({ response: { status: 422, data } });

describe('creditRefusal', () => {
    it('reads a declined and a referred body with their reasons', () => {
        expect(creditRefusal(err({ decision: 'declined', reasons: ['ARREARS'] }))).toEqual({ decision: 'declined', reasons: ['ARREARS'] });
        expect(creditRefusal(err({ decision: 'referred', reasons: [] }))).toEqual({ decision: 'referred', reasons: [] });
    });
    it('treats missing or malformed reasons as none and keeps only strings', () => {
        expect(creditRefusal(err({ decision: 'declined' }))?.reasons).toEqual([]);
        expect(creditRefusal(err({ decision: 'declined', reasons: 'x' }))?.reasons).toEqual([]);
        expect(creditRefusal(err({ decision: 'declined', reasons: ['A', 3] }))?.reasons).toEqual(['A']);
    });
    it('is undefined for any other failure', () => {
        expect(creditRefusal(null)).toBeUndefined();
        expect(creditRefusal(new Error('x'))).toBeUndefined();
        expect(creditRefusal(err({ error: 'boom' }))).toBeUndefined();
        expect(creditRefusal(err({ decision: 'approved' }))).toBeUndefined();
    });
});

describe('creditReasonText', () => {
    it.each(['PRIOR_DEFAULTS', 'ARREARS', 'ARREARS_LIMIT_EXCEEDED', 'HIGH_MONTHLY_COMMITMENT'])(
        'has friendly copy for %s', (code) => {
            const text = creditReasonText(code);
            expect(text).not.toContain(code);
            expect(text).not.toMatch(/generic|policy applies/);
        });
    it('falls back to a generic phrase for an unknown code', () => {
        expect(creditReasonText('NEW_RULE')).toBe('a rule of our credit policy applies to this order');
    });
});

describe('creditRefusalCopy', () => {
    it('frames a referral as under review and de-duplicates reasons', () => {
        const c = creditRefusalCopy({ decision: 'referred', reasons: ['ARREARS', 'ARREARS', 'PRIOR_DEFAULTS'] });
        expect(c.title).toBe('Your order is under review');
        expect(c.reasons).toHaveLength(2);
    });
    it('frames a decline as not placed', () => {
        expect(creditRefusalCopy({ decision: 'declined', reasons: [] })).toMatchObject({ title: 'We could not place this order', reasons: [] });
    });
    it.each(['TENURE_12M', 'TENURE_24M', 'EXEMPT_CUSTOMER'])('never lists the in-favour code %s as a reason', (code) => {
        expect(creditRefusalCopy({ decision: 'referred', reasons: [code, 'ARREARS'] }).reasons).toEqual([creditReasonText('ARREARS')]);
        expect(creditRefusalCopy({ decision: 'declined', reasons: [code] }).reasons).toEqual([]);
    });
    it('shows only the defaults line for TENURE_24M plus PRIOR_DEFAULTS', () => {
        expect(creditRefusalCopy({ decision: 'declined', reasons: ['TENURE_24M', 'PRIOR_DEFAULTS'] }).reasons)
            .toEqual(['there are missed payments on your account in the last 24 months']);
    });
});
