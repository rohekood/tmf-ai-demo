import { describe, expect, it } from 'vitest';
import { saveErrorMessage } from './saveError';

const withData = (data: unknown) => ({ response: { status: 400, data } });

describe('saveErrorMessage', () => {
    it('uses a plain-string response body', () => {
        expect(saveErrorMessage(withData('  Name is taken '), 'fallback')).toBe('Name is taken');
    });

    it.each(['error', 'message', 'reason', 'detail'])('uses the %s field of a JSON body', (field) => {
        expect(saveErrorMessage(withData({ [field]: 'Because' }), 'fallback')).toBe('Because');
    });

    it('prefers error over the later fields and skips empty or non-string ones', () => {
        expect(saveErrorMessage(withData({ error: ' ', message: 42, reason: 'R' }), 'fallback')).toBe('R');
        expect(saveErrorMessage(withData({ error: 'E', message: 'M' }), 'fallback')).toBe('E');
    });

    it('falls back when there is no usable server text', () => {
        expect(saveErrorMessage(withData({}), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(withData(''), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(withData(null), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(new Error('Network Error'), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(null, 'fallback')).toBe('fallback');
        expect(saveErrorMessage(undefined, 'fallback')).toBe('fallback');
    });
});
