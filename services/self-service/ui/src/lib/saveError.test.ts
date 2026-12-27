import { describe, expect, it } from 'vitest';
import { saveErrorMessage, withoutReference } from './saveError';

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

describe('Reference stripping', () => {
    const id = '6f1c1d0e-0000-4000-8000-000000000002';

    it('drops a trailing UUID Reference and ends cleanly, without trailing whitespace', () => {
        const text = saveErrorMessage(withData({ error: `Failed to remove cart item: timed out.  Reference: ${id}  ` }), 'fallback');
        expect(text).toBe('Failed to remove cart item: timed out.');
        expect(text).not.toMatch(/\s$/);
        expect(text).not.toMatch(/Reference/i);
    });

    it('strips it from a plain-string body too', () => {
        expect(saveErrorMessage(withData(`Boom. Reference: ${id.toUpperCase()}`), 'fallback')).toBe('Boom.');
    });

    it('leaves a reason with no Reference unchanged', () => {
        expect(withoutReference('Name is taken')).toBe('Name is taken');
        expect(saveErrorMessage(withData({ message: 'Name is taken' }), 'fallback')).toBe('Name is taken');
    });

    it('leaves a non-UUID id alone', () => {
        expect(withoutReference('Boom. Reference: abc123')).toBe('Boom. Reference: abc123');
        expect(withoutReference(`Boom. Reference: ${id}-extra`)).toBe(`Boom. Reference: ${id}-extra`);
    });

    it('only strips a trailing Reference', () => {
        expect(withoutReference(`Reference: ${id} was lost`)).toBe(`Reference: ${id} was lost`);
    });

    it('falls back when nothing but the Reference was left', () => {
        expect(saveErrorMessage(withData({ error: `Reference: ${id}` }), 'fallback')).toBe('fallback');
    });
});
