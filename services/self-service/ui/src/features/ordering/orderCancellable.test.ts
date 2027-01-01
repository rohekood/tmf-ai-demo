import { describe, it, expect } from 'vitest';
import { canOfferCancel } from './orderCancellable';

describe('canOfferCancel', () => {
    it.each(['acknowledged', 'pending', 'inProgress', 'completed', 'partial'])('offers a cancel in state %s', (state) => {
        expect(canOfferCancel(state)).toBe(true);
    });

    it.each(['cancelled', 'rejected', 'failed', 'held', 'assessingCancellation', 'pendingCancellation'])('offers none in state %s', (state) => {
        expect(canOfferCancel(state)).toBe(false);
    });

    it('leaves the decision to Order Management when the order carries no state', () => {
        expect(canOfferCancel(undefined)).toBe(true);
        expect(canOfferCancel('')).toBe(true);
    });
});
