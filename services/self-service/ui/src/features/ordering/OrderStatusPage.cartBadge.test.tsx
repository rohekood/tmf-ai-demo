import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { act, render, screen } from '@testing-library/react';
import { useSyncExternalStore } from 'react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import OrderStatusPage from './OrderStatusPage';
import { CartBadge } from './CartBadge';
import { CART_ID_KEY, setCartId } from './storage';

// A tiny external store drives the saga status, so only OrderStatusPage re-renders when it changes:
// CartBadge has to learn about the cleared cart id through useCartId alone.
type Saga = { status: string; orderId?: string; cartId: string };
let saga: Saga;
const sagaListeners = new Set<() => void>();
function setSaga(next: Saga) {
    saga = next;
    sagaListeners.forEach((notify) => notify());
}

vi.mock('./api', () => ({
    useSagaStatus: () => ({
        data: useSyncExternalStore(
            (notify) => {
                sagaListeners.add(notify);
                return () => sagaListeners.delete(notify);
            },
            () => saga,
        ),
        isLoading: false,
        refetch: vi.fn(),
    }),
    useCart: (cartId?: string) => ({ data: cartId ? { items: [{ id: 'a' }, { id: 'b' }] } : undefined }),
}));

vi.mock('../events/useEventsWebSocket', () => ({
    useEventsWebSocket: () => ({ events: [], status: 'connecting', isConnected: false }),
}));

describe('cart badge when an order completes', () => {
    beforeEach(() => {
        localStorage.clear();
        vi.useFakeTimers();
        setCartId('cart-1');
        saga = { status: 'RUNNING', cartId: 'cart-1' };
    });
    afterEach(() => {
        vi.useRealTimers();
    });

    it('drops the count in the same tab, with no reload or outside re-render', () => {
        render(
            <MemoryRouter initialEntries={['/order/status/saga1']}>
                <CartBadge />
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                </Routes>
            </MemoryRouter>,
        );
        expect(screen.getByLabelText('2 items in cart')).toBeInTheDocument();

        act(() => setSaga({ status: 'COMPLETED', orderId: 'order1', cartId: 'cart-1' }));

        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
        expect(screen.queryByLabelText('2 items in cart')).not.toBeInTheDocument();
    });
});
