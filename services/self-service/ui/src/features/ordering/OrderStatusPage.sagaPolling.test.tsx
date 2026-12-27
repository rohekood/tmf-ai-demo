import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import OrderStatusPage from './OrderStatusPage';
import { CartBadge } from './CartBadge';
import { SAGA_POLL_INTERVAL_MS } from './api';
import { CART_ID_KEY, setCartId } from './storage';
import { createQueryWrapper } from '../../test/queryWrapper';
import { advancePolling } from '../../test/advancePolling';

// Only the HTTP layer is mocked: the real useSagaStatus (react-query polling) and useCart run, so the
// whole path poll -> COMPLETED -> clearCartId -> useCartId -> CartBadge is exercised end to end.
const getMock = vi.fn();
vi.mock('../../api/client', () => ({ apiClient: { get: (...a: unknown[]) => getMock(...a) } }));
vi.mock('../events/useEventsWebSocket', () => ({
    useEventsWebSocket: () => ({ events: [], status: 'connecting', isConnected: false }),
}));

let sagaStatus: string;
beforeEach(() => {
    localStorage.clear();
    vi.useFakeTimers({ shouldAdvanceTime: true });
    setCartId('cart-1');
    sagaStatus = 'RUNNING';
    getMock.mockImplementation(async (url: string) => {
        if (url === '/api/orders/saga/saga1') {
            return { data: { id: 'saga1', cartId: 'cart-1', status: sagaStatus, orderId: sagaStatus === 'COMPLETED' ? 'order1' : undefined } };
        }
        if (url === '/api/cart/cart-1') return { data: { id: 'cart-1', items: [{ id: 'a' }, { id: 'b' }] } };
        throw new Error(`unexpected GET ${url}`);
    });
});
afterEach(() => {
    vi.useRealTimers();
    vi.clearAllMocks();
});

describe('order status polling with the real useSagaStatus', () => {
    it('clears the cart badge once polling sees the saga COMPLETED', async () => {
        render(
            <MemoryRouter initialEntries={['/order/status/saga1']}>
                <CartBadge />
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                    <Route path="/order/confirmation/:orderId" element={<p>Confirmed</p>} />
                </Routes>
            </MemoryRouter>,
            { wrapper: createQueryWrapper().wrapper },
        );
        await advancePolling(0);
        expect(screen.getByLabelText('2 items in cart')).toBeInTheDocument();
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-1');

        sagaStatus = 'COMPLETED';
        await advancePolling(SAGA_POLL_INTERVAL_MS);
        await advancePolling(0);

        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
        expect(screen.queryByLabelText('2 items in cart')).not.toBeInTheDocument();
        // Terminal status stops the polling.
        const polls = () => getMock.mock.calls.filter(([url]) => url === '/api/orders/saga/saga1').length;
        const before = polls();
        await advancePolling(3 * SAGA_POLL_INTERVAL_MS);
        expect(polls()).toBe(before);
    });

    it('shows the error and neither retries nor polls when the BFF refuses the saga id with 400', async () => {
        getMock.mockImplementation(async () => {
            throw { response: { status: 400 }, message: 'Request failed with status code 400' };
        });
        render(
            <MemoryRouter initialEntries={['/order/status/null']}>
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                </Routes>
            </MemoryRouter>,
            { wrapper: createQueryWrapper().wrapper },
        );
        await advancePolling(0);
        expect(screen.getByRole('link', { name: /back to cart/i })).toBeInTheDocument();
        await advancePolling(3 * SAGA_POLL_INTERVAL_MS);
        const polls = () => getMock.mock.calls.filter(([url]) => url === '/api/orders/saga/null').length;
        expect(polls()).toBe(1);
    });
});
