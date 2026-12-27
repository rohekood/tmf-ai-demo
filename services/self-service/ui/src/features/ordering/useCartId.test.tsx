import { act, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { CART_ID_KEY, clearCartId, setCartId, subscribeCartId } from './storage';
import { useCartId } from './useCartId';

function fireStorage(key: string | null) {
    act(() => {
        window.dispatchEvent(new StorageEvent('storage', { key }));
    });
}

describe('useCartId', () => {
    beforeEach(() => localStorage.clear());
    afterEach(() => vi.restoreAllMocks());

    it('returns undefined when no cart id is stored', () => {
        const { result } = renderHook(() => useCartId());
        expect(result.current).toBeUndefined();
    });

    it('returns the stored cart id on mount', () => {
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        const { result } = renderHook(() => useCartId());
        expect(result.current).toBe('cart-1');
    });

    it('treats an empty stored value as no cart', () => {
        localStorage.setItem(CART_ID_KEY, '');
        const { result } = renderHook(() => useCartId());
        expect(result.current).toBeUndefined();
    });

    it('re-renders when the id is set and cleared in the same tab', () => {
        const { result } = renderHook(() => useCartId());
        act(() => setCartId('cart-2'));
        expect(result.current).toBe('cart-2');
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-2');
        act(() => clearCartId());
        expect(result.current).toBeUndefined();
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
    });

    it('updates every mounted consumer on a same-tab change', () => {
        const a = renderHook(() => useCartId());
        const b = renderHook(() => useCartId());
        act(() => setCartId('cart-3'));
        expect(a.result.current).toBe('cart-3');
        expect(b.result.current).toBe('cart-3');
    });

    it('re-renders on a storage event for the cart key from another tab', () => {
        const { result } = renderHook(() => useCartId());
        localStorage.setItem(CART_ID_KEY, 'cart-4');
        fireStorage(CART_ID_KEY);
        expect(result.current).toBe('cart-4');
        localStorage.removeItem(CART_ID_KEY);
        fireStorage(CART_ID_KEY);
        expect(result.current).toBeUndefined();
    });

    it('treats a storage event with a null key (clear all) as a change', () => {
        localStorage.setItem(CART_ID_KEY, 'cart-5');
        const { result } = renderHook(() => useCartId());
        expect(result.current).toBe('cart-5');
        localStorage.clear();
        fireStorage(null);
        expect(result.current).toBeUndefined();
    });

    it('ignores storage events for other keys', () => {
        let renders = 0;
        renderHook(() => {
            renders += 1;
            return useCartId();
        });
        const before = renders;
        fireStorage('somethingElse');
        expect(renders).toBe(before);
    });

    it('removes its listeners on unmount', () => {
        const add = vi.spyOn(window, 'addEventListener');
        const remove = vi.spyOn(window, 'removeEventListener');
        const { unmount, result } = renderHook(() => useCartId());
        const handler = add.mock.calls.find(([type]) => type === 'storage')?.[1];
        expect(handler).toBeDefined();
        unmount();
        expect(remove).toHaveBeenCalledWith('storage', handler);

        // A later same-tab or cross-tab change no longer touches the unmounted hook.
        const last = result.current;
        act(() => setCartId('cart-6'));
        fireStorage(CART_ID_KEY);
        expect(result.current).toBe(last);
    });

    it('drops the same-tab and storage listeners of an unsubscribed callback', () => {
        const spy = vi.fn();
        const unsubscribe = subscribeCartId(spy);
        act(() => setCartId('cart-7'));
        fireStorage(CART_ID_KEY);
        expect(spy).toHaveBeenCalledTimes(2);

        unsubscribe();
        spy.mockClear();
        act(() => setCartId('cart-8'));
        act(() => clearCartId());
        fireStorage(CART_ID_KEY);
        fireStorage(null);
        expect(spy).not.toHaveBeenCalled();
    });

    it('stops reading the store for an unmounted consumer on same-tab and storage changes', () => {
        const { unmount } = renderHook(() => useCartId());
        unmount();
        // A leaked listener would re-read the snapshot (localStorage.getItem) on every notification.
        const getItem = vi.spyOn(Storage.prototype, 'getItem');
        act(() => setCartId('cart-9'));
        act(() => clearCartId());
        fireStorage(CART_ID_KEY);
        expect(getItem).not.toHaveBeenCalled();
    });
});
