import { afterEach, describe, expect, it, vi } from 'vitest';
import { breakSessionStorage } from '../test/brokenSessionStorage';
import { safeSessionItem } from './safeStorage';

describe('safeSessionItem', () => {
    let restore: (() => void) | undefined;
    afterEach(() => {
        restore?.();
        restore = undefined;
        vi.restoreAllMocks();
        sessionStorage.clear();
    });

    it('reads, writes and removes through sessionStorage when it works', () => {
        const item = safeSessionItem('k');
        expect(item.get()).toBeNull();
        item.set('v');
        expect(sessionStorage.getItem('k')).toBe('v');
        expect(item.get()).toBe('v');
        item.remove();
        expect(sessionStorage.getItem('k')).toBeNull();
        expect(item.get()).toBeNull();
    });

    it.each(['methods', 'access'] as const)('keeps the value in memory when sessionStorage is unusable (%s)', (mode) => {
        restore = breakSessionStorage(mode);
        const item = safeSessionItem('k');
        expect(item.get()).toBeNull();
        item.set('mem');
        expect(item.get()).toBe('mem');
        item.remove();
        expect(item.get()).toBeNull();
    });

    it('a failed write makes memory authoritative until a write succeeds again', () => {
        const item = safeSessionItem('k');
        sessionStorage.setItem('k', 'stale');
        restore = breakSessionStorage();
        item.set('mem');
        expect(item.get()).toBe('mem');
        restore();
        restore = undefined;
        item.set('real');
        expect(item.get()).toBe('real');
        expect(sessionStorage.getItem('k')).toBe('real');
    });

    it('a failed remove does not resurrect the still-stored value, and recovers on a later remove', () => {
        const item = safeSessionItem('k');
        item.set('kept');
        restore = breakSessionStorage();
        item.remove();
        restore();
        restore = undefined;
        // storage still holds 'kept' but the failed remove made memory authoritative
        expect(sessionStorage.getItem('k')).toBe('kept');
        expect(item.get()).toBeNull();
        item.remove();
        sessionStorage.setItem('k', 'other');
        expect(item.get()).toBe('other');
    });

    it('reads fall back to the last set value when only reading throws', () => {
        const item = safeSessionItem('k');
        item.set('ok');
        restore = breakSessionStorage('access');
        expect(item.get()).toBe('ok');
    });
});
