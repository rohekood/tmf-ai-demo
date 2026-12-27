import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import { act, render, waitFor } from '@testing-library/react';
import { QueryClient, QueryClientProvider } from '@tanstack/react-query';
import { AuthContext, fallbackAuthClient } from './context';
import { useSessionCleanup } from './useSessionCleanup';
import { useCart } from '../features/ordering/api';
import { useCartId } from '../features/ordering/useCartId';
import { CART_ID_KEY, CART_OWNER_KEY } from '../features/ordering/storage';
import { apiClient } from '../api/client';

vi.mock('../api/client', () => ({ apiClient: { get: vi.fn() } }));

const sha256 = async (s: string) =>
    Array.from(new Uint8Array(await crypto.subtle.digest('SHA-256', new TextEncoder().encode(s))), (b) =>
        b.toString(16).padStart(2, '0'),
    ).join('');

/** The real auth wiring (the hook feeding AuthContext) with a real cart read underneath. */
function App({ id }: { id?: string }) {
    const ownerVerified = useSessionCleanup(id !== undefined, false, id);
    return (
        <AuthContext.Provider value={{ ...fallbackAuthClient, isAuthenticated: id !== undefined, ownerVerified }}>
            <CartReader />
        </AuthContext.Provider>
    );
}
function CartReader() {
    useCart(useCartId());
    return null;
}
const requested = () => vi.mocked(apiClient.get).mock.calls.map((c) => c[0]);
const mount = (id?: string) => {
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    const ui = (i?: string) => (
        <QueryClientProvider client={client}>
            <App id={i} />
        </QueryClientProvider>
    );
    const view = render(ui(id));
    return { ...view, rerenderAs: (i?: string) => view.rerender(ui(i)) };
};

describe('cart reads wait for the verified owner', () => {
    let hashA = '';
    let release: () => void;
    beforeAll(async () => {
        hashA = await sha256('auth0|A');
    });
    beforeEach(() => {
        localStorage.clear();
        sessionStorage.clear();
        localStorage.setItem(CART_ID_KEY, 'cart-A');
        localStorage.setItem(CART_OWNER_KEY, hashA);
        vi.mocked(apiClient.get).mockReset().mockResolvedValue({ data: { items: [] } });
        // A digest that only completes when the test lets it: the window in which B's hash is still pending.
        const real = crypto.subtle.digest.bind(crypto.subtle);
        const gate = new Promise<void>((r) => (release = r));
        vi.spyOn(crypto.subtle, 'digest').mockImplementation(async (...args: Parameters<SubtleCrypto['digest']>) => {
            await gate;
            return real(...args);
        });
    });
    afterEach(() => vi.restoreAllMocks());

    it('never requests A\'s cart for B, before or after the clear lands', async () => {
        mount('auth0|B');
        await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
        expect(requested()).toEqual([]); // the window: B is authenticated, the hash is still pending
        await act(async () => { release(); });
        await waitFor(() => expect(localStorage.getItem(CART_ID_KEY)).toBeNull(), { timeout: 5000 });
        await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
        expect(requested().filter((u) => String(u).includes('cart-A'))).toEqual([]);
    });

    it('never requests A\'s cart when B signs in directly after A', async () => {
        const { rerenderAs } = mount('auth0|A');
        await act(async () => { release(); });
        await waitFor(() => expect(requested()).toEqual(['/api/cart/cart-A']));
        vi.mocked(apiClient.get).mockClear();
        // B's digest resolves immediately here, so hold it back again
        let releaseB!: () => void;
        const gateB = new Promise<void>((r) => (releaseB = r));
        const real = vi.mocked(crypto.subtle.digest).getMockImplementation()!;
        vi.mocked(crypto.subtle.digest).mockImplementation(async (...a: Parameters<SubtleCrypto['digest']>) => {
            await gateB;
            return real(...a);
        });
        rerenderAs('auth0|B');
        await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
        expect(requested()).toEqual([]);
        await act(async () => { releaseB(); });
        await waitFor(() => expect(localStorage.getItem(CART_ID_KEY)).toBeNull(), { timeout: 5000 });
        expect(requested()).toEqual([]);
    });

    it('requests the cart once the same owner is verified', async () => {
        mount('auth0|A');
        await act(async () => { await new Promise((r) => setTimeout(r, 20)); });
        expect(requested()).toEqual([]);
        await act(async () => { release(); });
        await waitFor(() => expect(requested()).toEqual(['/api/cart/cart-A']), { timeout: 5000 });
    });

    it('an anonymous visitor reads the cart at once, with no hash involved', async () => {
        mount(undefined);
        await waitFor(() => expect(requested()).toEqual(['/api/cart/cart-A']));
        expect(crypto.subtle.digest).not.toHaveBeenCalled();
    });

    it('a first visit with no cart makes no request and stays ready', async () => {
        localStorage.clear();
        mount('auth0|B');
        await act(async () => { release(); });
        await waitFor(() => expect(localStorage.getItem(CART_OWNER_KEY)).not.toBeNull(), { timeout: 5000 });
        expect(requested()).toEqual([]);
    });
});
