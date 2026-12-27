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
        // storage is the source of truth again: an external change is visible
        sessionStorage.setItem('k', 'external');
        expect(item.get()).toBe('external');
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

    it('two keys never share memory or memoryOnly state', () => {
        restore = breakSessionStorage();
        const a = safeSessionItem('a');
        const b = safeSessionItem('b');
        a.set('A');
        expect(b.get()).toBeNull();
        b.set('B');
        expect(a.get()).toBe('A');
        a.remove();
        expect(b.get()).toBe('B');
        restore();
        restore = undefined;
        // a is memoryOnly (failed remove), b is too; a recovers on its own write without touching b's authority
        sessionStorage.setItem('b', 'stored-b');
        a.set('A2');
        expect(sessionStorage.getItem('a')).toBe('A2');
        expect(a.get()).toBe('A2');
        expect(b.get()).toBe('B');
    });

    it('a key whose storage works is not affected by another key that failed', () => {
        const ok = safeSessionItem('ok');
        const bad = safeSessionItem('bad');
        const real = window.sessionStorage;
        const setSpy = vi.fn((k: string, v: string) => {
            if (k === 'bad') throw new Error('quota');
            real.setItem(k, v);
        });
        restore = breakSessionStorage();
        Object.defineProperty(window, 'sessionStorage', {
            configurable: true,
            get: () => ({ getItem: (k: string) => real.getItem(k), setItem: setSpy, removeItem: (k: string) => real.removeItem(k) }),
        });
        bad.set('x');
        ok.set('y');
        real.setItem('ok', 'external');
        expect(ok.get()).toBe('external');
        expect(bad.get()).toBe('x');
    });

    it('when only setItem throws, a failed write is authoritative in memory over a readable stale value', () => {
        const real = window.sessionStorage;
        real.setItem('k', 'stale');
        restore = breakSessionStorage();
        Object.defineProperty(window, 'sessionStorage', {
            configurable: true,
            get: () => ({
                getItem: (k: string) => real.getItem(k),
                setItem: () => {
                    throw new Error('quota');
                },
                removeItem: (k: string) => real.removeItem(k),
            }),
        });
        const item = safeSessionItem('k');
        item.set('fresh');
        expect(item.get()).toBe('fresh');
    });
});
