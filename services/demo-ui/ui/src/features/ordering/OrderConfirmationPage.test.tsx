import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import OrderConfirmationPage from './OrderConfirmationPage';
import * as api from './api';

vi.mock('./api', () => ({
    useCart: vi.fn(),
}));

const fee = { amount: 59.99, netAmount: 49.99, taxAmount: 10, taxRate: 0.2, currency: 'EUR' };
const cart = {
    id: 'c1',
    status: 'Closed',
    items: [
        { id: 'i1', name: 'Fiber Internet 500 Installed', quantity: 1, price: 79.9, currency: 'EUR', oneTime: fee },
        { id: 'i2', offeringId: 'off-2', quantity: 2, price: 5, currency: 'EUR' },
    ],
    totalPrice: 95.88,
    netAmount: 79.9,
    taxAmount: 15.98,
    taxRate: 0.2,
    currency: 'EUR',
    oneTime: fee,
};

function renderPage(state?: unknown, data?: unknown) {
    vi.mocked(api.useCart).mockReturnValue({ data } as unknown as ReturnType<typeof api.useCart>);
    return render(
        <MemoryRouter initialEntries={[{ pathname: '/order/confirmation/ord-1', state }]}>
            <Routes>
                <Route path="/order/confirmation/:orderId" element={<OrderConfirmationPage />} />
            </Routes>
        </MemoryRouter>
    );
}

describe('OrderConfirmationPage', () => {
    beforeEach(() => vi.mocked(api.useCart).mockReset());

    it('renders confirmation message and links back to Check Availability, not the admin start page', () => {
        renderPage();

        expect(screen.getByText('Order Confirmed!')).toBeInTheDocument();
        expect(screen.getByText('ord-1')).toBeInTheDocument();
        expect(screen.queryByRole('link', { name: /Dashboard/i })).not.toBeInTheDocument();
        const link = screen.getByRole('link', { name: /Check availability for another address/i });
        expect(link).toHaveAttribute('href', '/order/qualify');
        expect(screen.queryByTestId('order-summary')).not.toBeInTheDocument();
    });

    it('reads the cart the order was placed from, and none without one', () => {
        renderPage({ cartId: 'c1' }, cart);
        expect(api.useCart).toHaveBeenLastCalledWith('c1');
        renderPage();
        expect(api.useCart).toHaveBeenLastCalledWith(undefined);
    });

    it('shows the items, the total per month and the one-time fee as its own line', () => {
        renderPage({ cartId: 'c1' }, cart);
        const summary = screen.getByTestId('order-summary');
        expect(summary).toHaveTextContent('Fiber Internet 500 Installed (x1)');
        expect(summary).toHaveTextContent('off-2 (x2)');
        expect(screen.getByTestId('item-onetime')).toHaveTextContent('+ €59.99 one-time install fee');
        expect(screen.getByText('Total per month')).toBeInTheDocument();
        expect(screen.getByText('€95.88')).toBeInTheDocument();
        expect(screen.getByTestId('cart-onetime-gross')).toHaveTextContent('€59.99');
        expect(screen.getByText(/charged with first bill/i)).toBeInTheDocument();
    });

    it('has no fee line for an order without a fee', () => {
        renderPage({ cartId: 'c1' }, {
            ...cart, oneTime: undefined, items: [{ ...cart.items[1], price: 79.9, quantity: 1 }], netAmount: undefined,
        });
        expect(screen.getByText('Total per month')).toBeInTheDocument();
        expect(screen.queryByTestId('cart-onetime')).not.toBeInTheDocument();
    });

    it.each([
        ['an unknown cart', null],
        ['a cart without items', { ...cart, items: [] }],
    ])('shows no summary for %s', (_n, data) => {
        renderPage({ cartId: 'c1' }, data);
        expect(screen.queryByTestId('order-summary')).not.toBeInTheDocument();
        expect(screen.getByText('Order Confirmed!')).toBeInTheDocument();
    });
});
