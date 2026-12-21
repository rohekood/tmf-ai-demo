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

    const nginx502 = '<html>\r\n<head><title>502 Bad Gateway</title></head>\r\n<body><center><h1>502 Bad Gateway</h1></center><hr><center>nginx</center></body>\r\n</html>';

    it('falls back for an HTML body (nginx 502 page)', () => {
        expect(saveErrorMessage(withData(nginx502), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(withData({ error: nginx502 }), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(withData('Oops <!DOCTYPE html>'), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(withData({ message: 'x <HTML>' }), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(withData('  <p>no</p>'), 'fallback')).toBe('fallback');
    });

    it('falls back for a string longer than 200 characters but shows exactly 200', () => {
        expect(saveErrorMessage(withData('a'.repeat(201)), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(withData({ detail: 'a'.repeat(201) }), 'fallback')).toBe('fallback');
        expect(saveErrorMessage(withData('a'.repeat(200)), 'fallback')).toBe('a'.repeat(200));
    });

    it('still shows short plain text', () => {
        expect(saveErrorMessage(withData('Name is taken'), 'fallback')).toBe('Name is taken');
    });
});
