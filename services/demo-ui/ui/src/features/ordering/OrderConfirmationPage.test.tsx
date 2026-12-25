import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import OrderConfirmationPage from './OrderConfirmationPage';
import * as api from './api';

vi.mock('./api', () => ({
    useOrder: vi.fn(),
}));

const fee = { amount: 59.99, netAmount: 49.99, taxAmount: 10, taxRate: 0.2, currency: 'EUR' };
const cart = {
    id: 'c1',
    status: 'Active',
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

function renderPage(data?: unknown, isError = false) {
    vi.mocked(api.useOrder).mockReturnValue({ data, isError } as unknown as ReturnType<typeof api.useOrder>);
    return render(
        <MemoryRouter initialEntries={['/order/confirmation/ord-1']}>
            <Routes>
                <Route path="/order/confirmation/:orderId" element={<OrderConfirmationPage />} />
            </Routes>
        </MemoryRouter>
    );
}

describe('OrderConfirmationPage', () => {
    beforeEach(() => vi.mocked(api.useOrder).mockReset());

    it('renders confirmation message and links back to Check Availability, not the admin start page', () => {
        renderPage();

        expect(screen.getByText('Order Confirmed!')).toBeInTheDocument();
        expect(screen.getByText('ord-1')).toBeInTheDocument();
        expect(screen.queryByRole('link', { name: /Dashboard/i })).not.toBeInTheDocument();
        const link = screen.getByRole('link', { name: /Check availability for another address/i });
        expect(link).toHaveAttribute('href', '/order/qualify');
        expect(screen.queryByTestId('order-summary')).not.toBeInTheDocument();
        expect(screen.queryByTestId('order-summary-unavailable')).not.toBeInTheDocument();
    });

    it('reads the order by its id from the route, not the cart', () => {
        renderPage(cart);
        expect(api.useOrder).toHaveBeenLastCalledWith('ord-1');
    });

    it('says the summary is unavailable, and keeps the order id, when the order cannot be read', () => {
        renderPage(undefined, true);
        expect(screen.getByTestId('order-summary-unavailable')).toHaveTextContent(/order summary is not available/i);
        expect(screen.getByText('ord-1')).toBeInTheDocument();
        expect(screen.queryByTestId('order-summary')).not.toBeInTheDocument();
    });

    it('shows the items, the total per month and the one-time fee as its own line', () => {
        renderPage(cart);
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
        renderPage({
            ...cart, oneTime: undefined, items: [{ ...cart.items[1], price: 79.9, quantity: 1 }], netAmount: undefined,
        });
        expect(screen.getByText('Total per month')).toBeInTheDocument();
        expect(screen.queryByTestId('cart-onetime')).not.toBeInTheDocument();
    });

    it.each([
        ['an order without data', null],
        ['an order without items', { ...cart, items: [] }],
    ])('shows no summary for %s', (_n, data) => {
        renderPage(data);
        expect(screen.queryByTestId('order-summary')).not.toBeInTheDocument();
        expect(screen.getByText('Order Confirmed!')).toBeInTheDocument();
    });
});
