import { describe, it, expect, beforeEach } from 'vitest';
import { renderHook } from '@testing-library/react';
import { useSessionCleanup } from './useSessionCleanup';
import { CART_ID_KEY, getQualifiedLines, saveQualifiedService } from '../features/ordering/storage';

const addr = { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' };
type P = { auth: boolean; loading: boolean; id?: string };

describe('useSessionCleanup', () => {
    beforeEach(() => {
        localStorage.clear();
        sessionStorage.clear();
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        localStorage.setItem(CART_ID_KEY, 'cart-1');
    });
    const setup = (initial: P) => renderHook((p: P) => useSessionCleanup(p.auth, p.loading, p.id), { initialProps: initial });
    const kept = () => Object.keys(getQualifiedLines('cart-1')).length === 1;

    it('clears the snapshot (not the cart id) when an authenticated session ends without logout', () => {
        const { rerender } = setup({ auth: true, loading: false, id: 'u1' });
        expect(kept()).toBe(true);
        rerender({ auth: false, loading: false });
        expect(kept()).toBe(false);
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-1');
    });

    it('clears the snapshot and the cart id when a different user signs in', () => {
        const { rerender } = setup({ auth: true, loading: false, id: 'u1' });
        rerender({ auth: true, loading: false, id: 'u2' });
        expect(kept()).toBe(false);
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
    });

    it('does nothing for the same user, while loading, or before ever being authenticated', () => {
        const { rerender } = setup({ auth: false, loading: false });
        rerender({ auth: false, loading: false });
        expect(kept()).toBe(true);
        rerender({ auth: true, loading: true, id: 'u1' });
        rerender({ auth: true, loading: false, id: 'u1' });
        rerender({ auth: true, loading: false, id: 'u1' });
        expect(kept()).toBe(true);
        // a transient loading state in between is not a session end
        rerender({ auth: false, loading: true });
        expect(kept()).toBe(true);
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-1');
    });

    it('treats a user without an id as one user', () => {
        const { rerender } = setup({ auth: true, loading: false });
        rerender({ auth: true, loading: false });
        expect(kept()).toBe(true);
        rerender({ auth: false, loading: false });
        expect(kept()).toBe(false);
    });
});
