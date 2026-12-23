import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { act, renderHook } from '@testing-library/react';
import { useSessionCleanup } from './useSessionCleanup';
import { CART_ID_KEY, CART_OWNER_KEY, getQualifiedLines, saveQualifiedService } from '../features/ordering/storage';

const addr = { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' };
type P = { auth: boolean; loading: boolean; id?: string };

const sha256 = async (s: string) =>
    Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(s))), (b) =>
        b.toString(16).padStart(2, '0'),
    ).join('');

describe('useSessionCleanup', () => {
    beforeEach(() => {
        localStorage.clear();
        sessionStorage.clear();
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        localStorage.setItem(CART_ID_KEY, 'cart-1');
    });
    afterEach(() => vi.unstubAllGlobals());

    const flush = () => act(async () => { await new Promise((r) => setTimeout(r, 0)); });
    const setup = (initial: P) => renderHook((p: P) => useSessionCleanup(p.auth, p.loading, p.id), { initialProps: initial });
    const snapshotKept = () => Object.keys(getQualifiedLines('cart-1')).length === 1;
    const cartKept = () => localStorage.getItem(CART_ID_KEY) === 'cart-1';
    const A: P = { auth: true, loading: false, id: 'auth0|A' };
    const B: P = { auth: true, loading: false, id: 'auth0|B' };
    const out: P = { auth: false, loading: false };

    it('clears the snapshot, keeps the cart id and the owner marker when the session ends', async () => {
        const { rerender } = setup(A);
        await flush();
        rerender(out);
        await flush();
        expect(snapshotKept()).toBe(false);
        expect(cartKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBe(await sha256('auth0|A'));
    });

    it('A -> logout -> B clears the cart id and the snapshots and records B as the owner', async () => {
        const { rerender } = setup(A);
        await flush();
        rerender(out);
        rerender(B);
        await flush();
        expect(snapshotKept()).toBe(false);
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
        expect(localStorage.getItem(CART_OWNER_KEY)).toBe(await sha256('auth0|B'));
    });

    it('A -> logout -> A keeps the cart id', async () => {
        const { rerender } = setup(A);
        await flush();
        rerender(out);
        rerender(A);
        await flush();
        expect(cartKept()).toBe(true);
    });

    it('A -> reload -> A keeps the cart id and the snapshot', async () => {
        const first = setup(A);
        await flush();
        first.unmount();
        setup(A);
        await flush();
        expect(cartKept()).toBe(true);
        expect(snapshotKept()).toBe(true);
    });

    it('reload as B with A as the stored owner clears the cart id and the snapshots', async () => {
        localStorage.setItem(CART_OWNER_KEY, await sha256('auth0|A'));
        setup(B);
        await flush();
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
        expect(snapshotKept()).toBe(false);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBe(await sha256('auth0|B'));
    });

    it('an anonymous cart (no owner) is kept and claimed on first login, storing only a hash', async () => {
        setup(A);
        await flush();
        expect(cartKept()).toBe(true);
        expect(snapshotKept()).toBe(true);
        const owner = localStorage.getItem(CART_OWNER_KEY);
        expect(owner).toBe(await sha256('auth0|A'));
        expect(owner).not.toContain('auth0|A');
    });

    it('a direct A -> B change also clears', async () => {
        const { rerender } = setup(A);
        await flush();
        rerender(B);
        await flush();
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
    });

    it('does nothing while loading, or for a visitor who never authenticated', async () => {
        const { rerender } = setup(out);
        rerender(out);
        rerender({ auth: true, loading: true, id: 'auth0|A' });
        await flush();
        expect(snapshotKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
        rerender({ auth: false, loading: true });
        expect(snapshotKept()).toBe(true);
        expect(cartKept()).toBe(true);
    });

    it('a missing sub is not a user switch and does not claim the cart', async () => {
        localStorage.setItem(CART_OWNER_KEY, await sha256('auth0|A'));
        const { rerender } = setup({ auth: true, loading: false });
        await flush();
        expect(cartKept()).toBe(true);
        expect(snapshotKept()).toBe(true);
        // the sub arriving later, as the stored owner, is no switch either
        rerender(A);
        await flush();
        expect(cartKept()).toBe(true);
        rerender(out);
        expect(snapshotKept()).toBe(false);
    });

    it('a missing sub with no owner leaves the marker unset', async () => {
        setup({ auth: true, loading: false });
        await flush();
        expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
        expect(cartKept()).toBe(true);
    });

    it('discards a hash that finishes after the state moved on', async () => {
        localStorage.setItem(CART_OWNER_KEY, await sha256('auth0|A'));
        const { rerender, unmount } = setup(B);
        rerender(out); // cancels B's pending comparison
        await flush();
        expect(cartKept()).toBe(true);
        unmount();
    });

    it('fails safe without crypto.subtle: clears the cart id and snapshots, stores no marker', async () => {
        vi.stubGlobal('crypto', {});
        setup(A);
        await flush();
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
        expect(snapshotKept()).toBe(false);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
    });
});
