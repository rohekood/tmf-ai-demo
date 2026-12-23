import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

type Storage_ = typeof import('./storage');
type Hook_ = typeof import('./useCartId');

// storage.ts keeps module-level fallback state, so load a fresh copy per test.
async function load(): Promise<{ s: Storage_; h: Hook_ }> {
    vi.resetModules();
    return { s: await import('./storage'), h: await import('./useCartId') };
}

const boom = () => {
    throw new DOMException('denied', 'SecurityError');
};

describe('cart id storage when localStorage is unavailable', () => {
    beforeEach(() => localStorage.clear());
    afterEach(() => {
        vi.restoreAllMocks();
        localStorage.clear();
    });

    describe('every Storage method throws (quota / disabled)', () => {
        beforeEach(() => {
            vi.spyOn(Storage.prototype, 'getItem').mockImplementation(boom);
            vi.spyOn(Storage.prototype, 'setItem').mockImplementation(boom);
            vi.spyOn(Storage.prototype, 'removeItem').mockImplementation(boom);
        });

        it('renders with no cart and does not throw', async () => {
            const { h } = await load();
            const { result } = renderHook(() => h.useCartId());
            expect(result.current).toBeUndefined();
        });

        it('keeps the cart id in memory for the session and notifies subscribers', async () => {
            const { s, h } = await load();
            const a = renderHook(() => h.useCartId());
            const spy = vi.fn();
            s.subscribeCartId(spy);
            act(() => s.setCartId('mem-1'));
            expect(a.result.current).toBe('mem-1');
            expect(s.getCartId()).toBe('mem-1');
            expect(spy).toHaveBeenCalledTimes(1);
            act(() => s.clearCartId());
            expect(a.result.current).toBeUndefined();
            expect(spy).toHaveBeenCalledTimes(2);
        });
    });

    it('a failed clear does not resurrect the still-stored id', async () => {
        const { s } = await load();
        s.setCartId('kept');
        vi.spyOn(Storage.prototype, 'removeItem').mockImplementation(boom);
        s.clearCartId();
        expect(s.getCartId()).toBeUndefined();
    });

    it('a failed write falls back to memory even though reads still work', async () => {
        const { s } = await load();
        vi.spyOn(Storage.prototype, 'setItem').mockImplementation(boom);
        s.setCartId('mem-2');
        expect(s.getCartId()).toBe('mem-2');
    });

    it('returns to localStorage once a write succeeds again', async () => {
        const { s } = await load();
        const set = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(boom);
        s.setCartId('mem-3');
        set.mockRestore();
        s.setCartId('real-1');
        expect(localStorage.getItem('cartId')).toBe('real-1');
        localStorage.setItem('cartId', 'other-tab');
        expect(s.getCartId()).toBe('other-tab');
    });

    it('reads fall back to the last set id when only getItem throws', async () => {
        const { s } = await load();
        s.setCartId('set-ok');
        vi.spyOn(Storage.prototype, 'getItem').mockImplementation(boom);
        expect(s.getCartId()).toBe('set-ok');
    });

    it('returns to localStorage once a clear succeeds again', async () => {
        const { s } = await load();
        const set = vi.spyOn(Storage.prototype, 'setItem').mockImplementation(boom);
        s.setCartId('mem-5');
        set.mockRestore();
        s.clearCartId();
        localStorage.setItem('cartId', 'other-tab');
        expect(s.getCartId()).toBe('other-tab');
    });

    it('survives window.localStorage itself throwing on access', async () => {
        const desc = Object.getOwnPropertyDescriptor(globalThis, 'localStorage');
        Object.defineProperty(globalThis, 'localStorage', { configurable: true, get: boom });
        try {
            const { s, h } = await load();
            const { result } = renderHook(() => h.useCartId());
            expect(result.current).toBeUndefined();
            act(() => s.setCartId('mem-4'));
            expect(result.current).toBe('mem-4');
            act(() => s.clearCartId());
            expect(result.current).toBeUndefined();
        } finally {
            if (desc) Object.defineProperty(globalThis, 'localStorage', desc);
        }
    });

    describe('accepted edge cases of the fallback', () => {
        it('while memoryOnly, a cross-tab storage event notifies subscribers but getCartId keeps the memory id', async () => {
            const { s } = await load();
            vi.spyOn(Storage.prototype, 'setItem').mockImplementation(boom);
            s.setCartId('mem-a');
            const spy = vi.fn();
            s.subscribeCartId(spy);
            // another tab writes a different id; the event reaches us, the (working) read is ignored
            vi.spyOn(Storage.prototype, 'setItem').mockRestore();
            localStorage.setItem('cartId', 'other-tab');
            window.dispatchEvent(new StorageEvent('storage', { key: 'cartId', newValue: 'other-tab' }));
            expect(spy).toHaveBeenCalledTimes(1);
            expect(s.getCartId()).toBe('mem-a');
        });

        it('after a successful write, a later throwing getItem can return a memory id another tab has changed', async () => {
            const { s } = await load();
            s.setCartId('mine');
            localStorage.setItem('cartId', 'changed-by-other-tab');
            expect(s.getCartId()).toBe('changed-by-other-tab');
            vi.spyOn(Storage.prototype, 'getItem').mockImplementation(boom);
            expect(s.getCartId()).toBe('mine');
        });
    });
});

describe('cart owner marker when localStorage is unavailable', () => {
    afterEach(() => vi.restoreAllMocks());

    it('reads as no owner and ignores writes instead of throwing', async () => {
        const { s } = await load();
        vi.spyOn(Storage.prototype, 'getItem').mockImplementation(boom);
        vi.spyOn(Storage.prototype, 'setItem').mockImplementation(boom);
        expect(s.getCartOwner()).toBeUndefined();
        expect(() => s.setCartOwner('abc')).not.toThrow();
    });
});
