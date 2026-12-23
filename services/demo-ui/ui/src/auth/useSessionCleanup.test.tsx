import { describe, it, expect, beforeAll, beforeEach, afterEach, vi, type MockInstance } from 'vitest';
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
    let hashA = '';
    let hashB = '';
    let digest: MockInstance<SubtleCrypto['digest']>;
    beforeAll(async () => {
        hashA = await sha256('auth0|A');
        hashB = await sha256('auth0|B');
    });
    beforeEach(() => {
        localStorage.clear();
        sessionStorage.clear();
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        digest = vi.spyOn(crypto.subtle, 'digest');
    });
    afterEach(() => {
        vi.unstubAllGlobals();
        vi.restoreAllMocks();
    });

    // The SHA-256 digest resolves on its own schedule (later under CPU load), so never wait a fixed tick:
    // wait for an observable outcome instead.
    const ownerIs = (hash: string) =>
        vi.waitFor(() => expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hash), { timeout: 5000 });
    /** Waits until `n` digests were requested and their continuations ran: a positive signal for "nothing changed" checks. */
    const hashesSettled = async (n: number) => {
        await vi.waitFor(() => expect(digest).toHaveBeenCalledTimes(n), { timeout: 5000 });
        await act(async () => {
            await Promise.all(digest.mock.results.map((r) => r.value));
            await new Promise((r) => setTimeout(r, 0)); // only microtasks remain once the digests resolved
        });
    };
    const setup = (initial: P) => renderHook((p: P) => useSessionCleanup(p.auth, p.loading, p.id), { initialProps: initial });
    const snapshotKept = () => Object.keys(getQualifiedLines('cart-1')).length === 1;
    const cartKept = () => localStorage.getItem(CART_ID_KEY) === 'cart-1';
    const A: P = { auth: true, loading: false, id: 'auth0|A' };
    const B: P = { auth: true, loading: false, id: 'auth0|B' };
    const out: P = { auth: false, loading: false };

    it('clears the snapshot, keeps the cart id and the owner marker when the session ends', async () => {
        const { rerender } = setup(A);
        await ownerIs(hashA);
        rerender(out);
        await vi.waitFor(() => expect(snapshotKept()).toBe(false), { timeout: 5000 });
        expect(cartKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hashA);
    });

    it('A -> logout -> B clears the cart id and the snapshots and records B as the owner', async () => {
        const { rerender } = setup(A);
        await ownerIs(hashA);
        rerender(out);
        rerender(B);
        await ownerIs(hashB);
        expect(snapshotKept()).toBe(false);
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
    });

    it('A -> logout -> A keeps the cart id', async () => {
        const { rerender } = setup(A);
        await ownerIs(hashA);
        rerender(out);
        rerender(A);
        await hashesSettled(2);
        expect(cartKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hashA);
    });

    it('A -> reload -> A keeps the cart id and the snapshot', async () => {
        const first = setup(A);
        await ownerIs(hashA);
        first.unmount();
        setup(A);
        await hashesSettled(2);
        expect(cartKept()).toBe(true);
        expect(snapshotKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hashA);
    });

    it('reload as B with A as the stored owner clears the cart id and the snapshots', async () => {
        localStorage.setItem(CART_OWNER_KEY, hashA);
        setup(B);
        await ownerIs(hashB);
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
        expect(snapshotKept()).toBe(false);
    });

    it('an anonymous cart (no owner) is kept and claimed on first login, storing only a hash', async () => {
        setup(A);
        await ownerIs(hashA);
        expect(cartKept()).toBe(true);
        expect(snapshotKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).not.toContain('auth0|A');
    });

    it('a direct A -> B change also clears', async () => {
        const { rerender } = setup(A);
        await ownerIs(hashA);
        rerender(B);
        await ownerIs(hashB);
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
    });

    it('does nothing while loading, or for a visitor who never authenticated', async () => {
        const { rerender } = setup(out);
        rerender(out);
        rerender({ auth: true, loading: true, id: 'auth0|A' });
        await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
        expect(digest).not.toHaveBeenCalled(); // nothing was even started
        expect(snapshotKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
        rerender({ auth: false, loading: true });
        expect(snapshotKept()).toBe(true);
        expect(cartKept()).toBe(true);
    });

    it('a missing sub is not a user switch and does not claim the cart', async () => {
        localStorage.setItem(CART_OWNER_KEY, hashA);
        const { rerender } = setup({ auth: true, loading: false });
        await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
        expect(digest).not.toHaveBeenCalled(); // no id: no comparison started
        expect(cartKept()).toBe(true);
        expect(snapshotKept()).toBe(true);
        // the sub arriving later, as the stored owner, is no switch either
        rerender(A);
        await hashesSettled(1);
        expect(cartKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hashA);
        rerender(out);
        expect(snapshotKept()).toBe(false);
    });

    it('a missing sub with no owner leaves the marker unset', async () => {
        setup({ auth: true, loading: false });
        await act(async () => { await new Promise((r) => setTimeout(r, 0)); });
        expect(digest).not.toHaveBeenCalled();
        expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
        expect(cartKept()).toBe(true);
    });

    it('discards a hash that finishes after the state moved on', async () => {
        localStorage.setItem(CART_OWNER_KEY, hashA);
        const { rerender, unmount } = setup(B);
        rerender(out); // cancels B's pending comparison
        await hashesSettled(1); // B's digest was requested and has fully resolved
        expect(cartKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hashA);
        unmount();
    });

    it('fails safe without crypto.subtle: clears the cart id and snapshots, stores no marker', async () => {
        vi.stubGlobal('crypto', {});
        setup(A);
        await vi.waitFor(() => expect(localStorage.getItem(CART_ID_KEY)).toBeNull(), { timeout: 5000 });
        expect(snapshotKept()).toBe(false);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
    });

    describe('hashUser failure modes', () => {
        it('subtle missing: clears the cart even with no owner stored (fail closed)', async () => {
            vi.stubGlobal('crypto', {});
            const { result } = setup(A);
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
            expect(snapshotKept()).toBe(false);
            expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
        });

        it('digest throws, no owner stored: a transient failure keeps the cart and stamps the unverified marker', async () => {
            digest.mockRejectedValue(new Error('transient'));
            const { result } = setup(A);
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(cartKept()).toBe(true);
            expect(snapshotKept()).toBe(true);
            expect(localStorage.getItem(CART_OWNER_KEY)).toBe('unverified');
        });

        it('digest throws again with the unverified marker: still kept (no real owner to protect)', async () => {
            localStorage.setItem(CART_OWNER_KEY, 'unverified');
            digest.mockRejectedValue(new Error('transient'));
            const { result } = setup(A);
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(cartKept()).toBe(true);
            expect(localStorage.getItem(CART_OWNER_KEY)).toBe('unverified');
        });

        it('A (digest fails) -> cart kept -> logout -> B (digest ok): B does not get the cart', async () => {
            digest.mockRejectedValueOnce(new Error('transient'));
            const { result, rerender } = setup(A);
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(cartKept()).toBe(true);
            rerender(out);
            rerender(B);
            await ownerIs(hashB);
            expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
            expect(snapshotKept()).toBe(false);
        });

        it('A (digest fails) -> cart created while unverifiable -> logout -> B (digest ok): B does not get it', async () => {
            digest.mockRejectedValueOnce(new Error('transient'));
            const { result, rerender } = setup(A);
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            saveQualifiedService('cart-a', addr, 'o9', 'Fibre 1000');
            localStorage.setItem(CART_ID_KEY, 'cart-a');
            rerender(out);
            rerender(B);
            await ownerIs(hashB);
            expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
            expect(Object.keys(getQualifiedLines('cart-a'))).toHaveLength(0);
        });

        it('A (digest ok) -> logout -> B (digest fails): the cart is cleared and A stays the marker owner', async () => {
            const { rerender } = setup(A);
            await ownerIs(hashA);
            rerender(out);
            digest.mockRejectedValue(new Error('transient'));
            rerender(B);
            await vi.waitFor(() => expect(localStorage.getItem(CART_ID_KEY)).toBeNull(), { timeout: 5000 });
            expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hashA);
        });

        it('the same user verified after a failed digest also starts from a clean cart (fail safe)', async () => {
            digest.mockRejectedValueOnce(new Error('transient'));
            const { result, rerender } = setup(A);
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            rerender(out);
            rerender(A);
            await ownerIs(hashA);
            expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
        });

        it('digest throws with an owner stored: a user switch cannot be ruled out, so the cart is cleared', async () => {
            localStorage.setItem(CART_OWNER_KEY, hashA);
            digest.mockRejectedValue(new Error('transient'));
            const { result } = setup(B);
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
            expect(snapshotKept()).toBe(false);
            expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hashA);
        });

        it('digest ok and the user changed: clears and records the new owner', async () => {
            localStorage.setItem(CART_OWNER_KEY, hashA);
            setup(B);
            await ownerIs(hashB);
            expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
        });
    });

    it('reports the owner as unverified from the first render until the hash for that id is done', async () => {
        const { result, rerender } = setup(A);
        expect(result.current).toBe(false); // the very first render of an authenticated user, before any effect
        await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
        rerender(B); // a direct switch is unverified again at once
        expect(result.current).toBe(false);
        await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
        rerender(out);
        expect(result.current).toBe(true);
        rerender(B); // verified state does not survive a logout
        expect(result.current).toBe(false);
        await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
    });

    it('is ready while loading, anonymous, or without an id', () => {
        expect(setup({ auth: false, loading: true }).result.current).toBe(true);
        expect(setup(out).result.current).toBe(true);
        expect(setup({ auth: true, loading: false }).result.current).toBe(true);
    });

    it('is ready after failing safe without crypto.subtle (the cart was cleared)', async () => {
        vi.stubGlobal('crypto', {});
        const { result } = setup(A);
        await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
    });

    it('keepCartWhenUnverifiable keeps the cart and snapshots without crypto.subtle and stores no marker', async () => {
        vi.stubGlobal('crypto', {});
        const { result } = renderHook(() => useSessionCleanup(true, false, 'dev', { keepCartWhenUnverifiable: true }));
        await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
        expect(cartKept()).toBe(true);
        expect(snapshotKept()).toBe(true);
        expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
    });

    it('keepCartWhenUnverifiable still clears a different verified owner', async () => {
        localStorage.setItem(CART_OWNER_KEY, hashA);
        const { result } = renderHook(() => useSessionCleanup(true, false, 'dev', { keepCartWhenUnverifiable: true }));
        await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
    });

    describe('compare-and-clear while the digest is pending', () => {
        const gateDigest = () => {
            // the spy is installed on the instance; the prototype still has the real digest
            const real = SubtleCrypto.prototype.digest.bind(crypto.subtle);
            let release!: () => void;
            const gate = new Promise<void>((r) => (release = r));
            digest.mockImplementation(async (...a: Parameters<SubtleCrypto['digest']>) => {
                await gate;
                return real(...a);
            });
            return release;
        };

        it('keeps a cart id created during the window, and drops only the stale cart snapshot', async () => {
            localStorage.setItem(CART_OWNER_KEY, hashA);
            const release = gateDigest();
            const { result } = setup(B);
            localStorage.setItem(CART_ID_KEY, 'cart-new'); // a cart created while the digest is pending
            saveQualifiedService('cart-new', addr, 'o2', 'Fibre 1000');
            act(() => release());
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-new');
            expect(Object.keys(getQualifiedLines('cart-new'))).toHaveLength(1);
            expect(snapshotKept()).toBe(false);
            expect(localStorage.getItem(CART_OWNER_KEY)).toBe(hashB);
        });

        it('keeps a cart created during the window when there was no cart id when the check started', async () => {
            localStorage.setItem(CART_OWNER_KEY, hashA);
            localStorage.removeItem(CART_ID_KEY);
            const release = gateDigest();
            const { result } = setup(B);
            localStorage.setItem(CART_ID_KEY, 'cart-new');
            act(() => release());
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-new');
        });

        it('still clears the cart id when it is unchanged during the window', async () => {
            localStorage.setItem(CART_OWNER_KEY, hashA);
            const release = gateDigest();
            const { result } = setup(B);
            act(() => release());
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
            expect(snapshotKept()).toBe(false);
        });

        it('keeps a cart created during the window when the digest throws, stamped unverified so a later verified user clears it', async () => {
            let release!: () => void;
            const gate = new Promise<void>((r) => (release = r));
            vi.stubGlobal('crypto', { subtle: { digest: async () => { await gate; throw new Error('transient'); } } });
            const { result } = setup(A);
            saveQualifiedService('cart-new', addr, 'o2', 'Fibre 1000');
            localStorage.setItem(CART_ID_KEY, 'cart-new');
            act(() => release());
            await vi.waitFor(() => expect(result.current).toBe(true), { timeout: 5000 });
            expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-new');
            expect(localStorage.getItem(CART_OWNER_KEY)).toBe('unverified');
            expect(Object.keys(getQualifiedLines('cart-new'))).toHaveLength(1);
        });
    });
});
