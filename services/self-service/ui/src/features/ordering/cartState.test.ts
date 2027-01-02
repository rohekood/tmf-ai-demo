import { describe, expect, it } from 'vitest';
import { percent, rateLabel } from './cartState';

describe('rateLabel', () => {
    it('writes a rate fraction as a plain percentage', () => {
        expect(rateLabel(0.2)).toBe('20%');
        expect(rateLabel(0.095)).toBe('9.5%');
    });

    it('is empty for an unknown or zero rate, never 0%', () => {
        expect(rateLabel(undefined)).toBe('');
        expect(rateLabel(0)).toBe('');
    });
});

describe('percent', () => {
    it('wraps the label in brackets for the total row, or is empty without one', () => {
        expect(percent(0.09)).toBe(' (9%)');
        expect(percent(undefined)).toBe('');
    });
});
