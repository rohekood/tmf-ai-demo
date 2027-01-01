import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen } from '@testing-library/react';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import OrderConfirmationPage from './OrderConfirmationPage';
import * as api from './api';

vi.mock('./api', () => ({
    useOrder: vi.fn(),
}));
// The installation step has its own tests (InstallationStep.test.tsx); here it is a marker.
vi.mock('./InstallationStep', () => ({
    default: ({ orderId }: { orderId: string }) => <div data-testid="installation-step-stub" data-order-id={orderId} />,
}));

// The cancel section has its own tests (CancelOrderSection.test.tsx); here it is a marker.
vi.mock('./CancelOrderSection', () => ({
    default: ({ orderId }: { orderId: string }) => <div data-testid="cancel-order-stub" data-order-id={orderId} />,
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

function renderPage(data?: unknown, isError = false, isLoading = false) {
    vi.mocked(api.useOrder).mockReturnValue({ data, isError, isLoading } as unknown as ReturnType<typeof api.useOrder>);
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
        expect(screen.getByTestId('order-summary-status')).toBeEmptyDOMElement();
    });

    it('offers the installation step for the order of the route', () => {
        renderPage();
        expect(screen.getByTestId('installation-step-stub')).toHaveAttribute('data-order-id', 'ord-1');
    });

    it('has no installation step without an order id in the route', () => {
        vi.mocked(api.useOrder).mockReturnValue({} as unknown as ReturnType<typeof api.useOrder>);
        render(
            <MemoryRouter initialEntries={['/order/confirmation']}>
                <Routes>
                    <Route path="/order/confirmation" element={<OrderConfirmationPage />} />
                </Routes>
            </MemoryRouter>
        );
        expect(screen.queryByTestId('installation-step-stub')).not.toBeInTheDocument();
    });

    it('reads the order by its id from the route, not the cart', () => {
        renderPage(cart);
        expect(api.useOrder).toHaveBeenLastCalledWith('ord-1');
    });

    it('says the summary is unavailable, and keeps the order id, when the order cannot be read', () => {
        renderPage(undefined, true);
        expect(screen.getByRole('status')).toHaveTextContent(/order summary is not available/i);
        expect(screen.getByText('ord-1')).toBeInTheDocument();
        expect(screen.queryByTestId('order-summary')).not.toBeInTheDocument();
    });

    it('shows a loading line, and no summary or error note, while the order is being read', () => {
        renderPage(undefined, false, true);
        expect(screen.getByRole('status')).toHaveTextContent('Loading your order summary');
        expect(screen.queryByTestId('order-summary')).not.toBeInTheDocument();
        expect(screen.queryByText(/not available/i)).not.toBeInTheDocument();
        expect(screen.getByText('ord-1')).toBeInTheDocument();
    });

    it('keeps the same live region from first render and only changes its text on error', () => {
        vi.mocked(api.useOrder).mockReturnValue({ isLoading: true } as unknown as ReturnType<typeof api.useOrder>);
        const { rerender } = render(
            <MemoryRouter initialEntries={['/order/confirmation/ord-1']}>
                <Routes>
                    <Route path="/order/confirmation/:orderId" element={<OrderConfirmationPage />} />
                </Routes>
            </MemoryRouter>
        );
        const region = screen.getByRole('status');
        // role=status already implies aria-live=polite.
        expect(region).not.toHaveAttribute('aria-live');
        expect(region).toHaveTextContent('Loading');

        vi.mocked(api.useOrder).mockReturnValue({ isError: true } as unknown as ReturnType<typeof api.useOrder>);
        rerender(
            <MemoryRouter initialEntries={['/order/confirmation/ord-1']}>
                <Routes>
                    <Route path="/order/confirmation/:orderId" element={<OrderConfirmationPage />} />
                </Routes>
            </MemoryRouter>
        );
        expect(screen.getAllByRole('status')).toHaveLength(1);
        expect(screen.getByRole('status')).toBe(region);
        expect(region).toHaveTextContent(/order summary is not available/i);
    });

    it('has an empty live region once the order has loaded', () => {
        renderPage(cart);
        expect(screen.getByRole('status')).toBeEmptyDOMElement();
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

    it('offers the cancel section for the order once it has loaded, and not before or when it cannot be read', () => {
        renderPage(cart);
        expect(screen.getByTestId('cancel-order-stub')).toHaveAttribute('data-order-id', 'ord-1');
        expect(screen.queryByTestId('order-cancelled')).not.toBeInTheDocument();
    });

    it.each(['acknowledged', 'pending', 'inProgress', 'completed', 'partial'])('offers the cancel section for an order in state %s', (state) => {
        renderPage({ ...cart, state });
        expect(screen.getByTestId('cancel-order-stub')).toBeInTheDocument();
    });

    it.each(['rejected', 'failed', 'held', 'assessingCancellation', 'pendingCancellation'])('does not offer a cancel for an order in state %s, which Order Management would refuse', (state) => {
        renderPage({ ...cart, state });
        expect(screen.queryByTestId('cancel-order-stub')).not.toBeInTheDocument();
        // Still the confirmation of an order that exists, not the cancelled notice.
        expect(screen.getByText('Order Confirmed!')).toBeInTheDocument();
    });

    it.each([
        ['loading', undefined, false, true],
        ['unreadable', undefined, true, false],
    ])('has no cancel section while the order is %s', (_n, data, isError, isLoading) => {
        renderPage(data, isError, isLoading);
        expect(screen.queryByTestId('cancel-order-stub')).not.toBeInTheDocument();
    });

    it('says a cancelled order is cancelled: no confirmation, no cancel, no installation', () => {
        renderPage({ ...cart, state: 'cancelled' });
        expect(screen.getByRole('heading', { level: 1 })).toHaveTextContent('Order cancelled');
        expect(screen.queryByText('Order Confirmed!')).not.toBeInTheDocument();
        expect(screen.queryByText('✓')).not.toBeInTheDocument();
        expect(screen.getByTestId('order-cancelled')).toHaveTextContent(/cancelled.*payment taken at checkout.*refunded in full to the payment method it was taken from/i);
        expect(screen.queryByTestId('cancel-order-stub')).not.toBeInTheDocument();
        expect(screen.queryByTestId('installation-step-stub')).not.toBeInTheDocument();
        // The order stays visible.
        expect(screen.getByText('ord-1')).toBeInTheDocument();
    });

    it('moves focus to the heading when the order turns cancelled, but not when it was cancelled on arrival', () => {
        const mount = () => (
            <MemoryRouter initialEntries={['/order/confirmation/ord-1']}>
                <Routes>
                    <Route path="/order/confirmation/:orderId" element={<OrderConfirmationPage />} />
                </Routes>
            </MemoryRouter>
        );
        vi.mocked(api.useOrder).mockReturnValue({ data: { ...cart, state: 'completed' } } as unknown as ReturnType<typeof api.useOrder>);
        const { rerender } = render(mount());
        expect(screen.getByRole('heading', { level: 1 })).not.toHaveFocus();
        vi.mocked(api.useOrder).mockReturnValue({ data: { ...cart, state: 'cancelled' } } as unknown as ReturnType<typeof api.useOrder>);
        rerender(mount());
        expect(screen.getByRole('heading', { level: 1 })).toHaveFocus();
    });

    it('does not steal focus for an order that is already cancelled when the page opens', () => {
        renderPage({ ...cart, state: 'cancelled' });
        expect(screen.getByRole('heading', { level: 1 })).not.toHaveFocus();
    });
});
