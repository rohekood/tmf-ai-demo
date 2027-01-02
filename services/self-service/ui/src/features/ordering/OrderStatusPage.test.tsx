import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { CART_ID_KEY, getQualifiedLines, saveQualifiedService } from './storage';
import { MemoryRouter, Route, Routes } from 'react-router-dom';
import OrderStatusPage from './OrderStatusPage';
import * as api from './api';
import { useEventsWebSocket } from '../events/useEventsWebSocket';
import type { LiveEvent } from '../events/useEventsWebSocket';

vi.mock('./api', () => ({
    useSagaStatus: vi.fn(),
}));

vi.mock('../events/useEventsWebSocket', () => ({
    useEventsWebSocket: vi.fn(() => ({ events: [], status: 'connecting', isConnected: false })),
}));

const mockNavigate = vi.fn();
vi.mock('react-router-dom', async () => {
    const actual = await vi.importActual('react-router-dom');
    return {
        ...actual,
        useNavigate: () => mockNavigate,
    };
});

describe('OrderStatusPage', () => {
    beforeEach(() => {
        localStorage.clear();
        mockNavigate.mockClear();
        vi.mocked(useEventsWebSocket).mockReturnValue({ events: [], status: 'connecting', isConnected: false });
    });

    it('renders loading state initially', () => {
        vi.mocked(api.useSagaStatus).mockReturnValue({
            data: undefined,
            isLoading: true,
        } as unknown as ReturnType<typeof api.useSagaStatus>);

        render(
            <MemoryRouter initialEntries={['/order/status/saga1']}>
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                </Routes>
            </MemoryRouter>
        );

        expect(screen.getByText('Loading order status...')).toBeInTheDocument();
    });

    it('navigates to confirmation when completed', () => {
        vi.useFakeTimers();
        vi.mocked(api.useSagaStatus).mockReturnValue({
            data: { status: 'COMPLETED', orderId: 'order123', cartId: 'cart9' },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useSagaStatus>);

        render(
            <MemoryRouter initialEntries={['/order/status/saga1']}>
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                </Routes>
            </MemoryRouter>
        );

        vi.runAllTimers();
        expect(mockNavigate).toHaveBeenCalledWith('/order/confirmation/order123');
        vi.useRealTimers();
    });

    it('renders failure state when saga fails', () => {
        vi.mocked(api.useSagaStatus).mockReturnValue({
            data: { status: 'FAILED', currentStep: 'PAYMENT' },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useSagaStatus>);

        render(
            <MemoryRouter initialEntries={['/order/status/saga1']}>
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                </Routes>
            </MemoryRouter>
        );

        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('Order processing failed');
        expect(within(alert).getByRole('link', { name: 'Modify Cart' })).toHaveAttribute('href', '/order/cart');
        expect(screen.getByTestId('step-payment')).toHaveAttribute('data-status', 'failed');
        expect(screen.getByText('FAILED')).toHaveClass('badge-danger');
        const modifyCartLink = screen.getByRole('link', { name: /Modify Cart/i });
        expect(modifyCartLink).toBeInTheDocument();
        expect(modifyCartLink).toHaveAttribute('href', '/order/cart');
    });

    function renderPage(result: object) {
        vi.mocked(api.useSagaStatus).mockReturnValue({ refetch: vi.fn(), ...result } as unknown as ReturnType<typeof api.useSagaStatus>);
        render(
            <MemoryRouter initialEntries={['/order/status/saga1']}>
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                </Routes>
            </MemoryRouter>
        );
    }

    it('shows a waiting state while the saga is not registered yet (404 retry window)', () => {
        renderPage({ data: undefined, isLoading: true, error: null, failureReason: { response: { status: 404 } } });
        expect(screen.getByText('Waiting for order to be registered')).toBeInTheDocument();
        expect(screen.queryByText('Loading order status...')).not.toBeInTheDocument();
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('keeps the plain loader for a first load that has not failed yet', () => {
        renderPage({ data: undefined, isLoading: true, error: null, failureReason: null });
        expect(screen.getByText('Loading order status...')).toBeInTheDocument();
    });

    it('keeps the plain loader while retrying a non-404 failure', () => {
        renderPage({ data: undefined, isLoading: true, error: null, failureReason: { response: { status: 500 } } });
        expect(screen.getByText('Loading order status...')).toBeInTheDocument();
    });

    it('shows the saga status as a badge and tracks progress', () => {
        renderPage({ data: { status: 'IN_PROGRESS', currentStep: 'PAYMENT' }, isLoading: false, error: null });
        expect(screen.getByText('IN_PROGRESS')).toHaveClass('badge-info');
        expect(screen.getByTestId('step-payment')).toHaveAttribute('data-status', 'current');
    });

    it('explains the rollback while COMPENSATING', () => {
        renderPage({ data: { status: 'COMPENSATING', currentStep: 'PAYMENT' }, isLoading: false, error: null });
        expect(screen.getByText('COMPENSATING')).toHaveClass('badge-warning');
        expect(screen.getByText(/rolling back/i)).toBeInTheDocument();
        expect(screen.getByRole('status')).toHaveTextContent(/rolling back/i);
        expect(screen.queryByRole('alert')).toBeNull();
    });

    it('tells the user the order timed out and offers the cart again', () => {
        renderPage({ data: { status: 'TIMED_OUT', currentStep: 'PAYMENT' }, isLoading: false, error: null });
        expect(screen.getByText('TIMED_OUT')).toHaveClass('badge-danger');
        expect(screen.getByRole('alert')).toHaveTextContent('Order timed out');
        expect(screen.getByRole('alert')).toHaveTextContent(/could not confirm your order in time/i);
        expect(screen.getByRole('alert')).toHaveTextContent(/check your orders before trying again/i);
        expect(screen.getByRole('alert')).not.toHaveTextContent(/cancel/i);
        expect(screen.getByRole('link', { name: 'Modify Cart' })).toHaveAttribute('href', '/order/cart');
        expect(screen.getByTestId('step-payment')).toHaveAttribute('data-status', 'failed');
    });

    it('tells the customer a referred order is held for review, with the reasons and the held order id', () => {
        renderPage({
            data: {
                status: 'HELD', currentStep: 'ORDER_HOLD', orderId: 'order-held-1',
                payload: { creditReferral: { reasons: ['TENURE_12M', 'ARREARS', 'ARREARS'] } },
            },
            isLoading: false, error: null,
        });
        expect(screen.getByText('HELD')).toHaveClass('badge-warning');
        const notice = screen.getByRole('status');
        expect(within(notice).getByRole('heading', { name: 'Your order is under review' })).toBeInTheDocument();
        expect(within(notice).getByText('There is an outstanding balance on your account')).toBeInTheDocument();
        expect(within(notice).getAllByRole('listitem')).toHaveLength(1);
        expect(notice).not.toHaveTextContent(/ARREARS|TENURE/);
        expect(notice).toHaveTextContent('Order ID: order-held-1');
        expect(screen.queryByRole('alert')).toBeNull();
        expect(screen.queryByRole('link', { name: 'Modify Cart' })).toBeNull();
        // TMF622 "held" is not "inProgress": own heading, no step tracker.
        expect(screen.getByRole('heading', { level: 1, name: 'Order Under Review' })).toBeInTheDocument();
        expect(screen.queryByText('Processing Order')).toBeNull();
        expect(screen.queryByTestId('step-inventory')).toBeNull();
    });

    it('still says under review for a held order without reasons or an order id yet', () => {
        renderPage({ data: { status: 'HELD', currentStep: 'ORDER_HOLD' }, isLoading: false, error: null });
        const notice = screen.getByRole('heading', { name: 'Your order is under review' }).parentElement as HTMLElement;
        expect(within(notice).queryByText('Why:')).toBeNull();
        expect(notice).not.toHaveTextContent('Order ID');
    });

    it('does not clear the cart while the order is held: it still belongs to the held order', () => {
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        renderPage({ data: { status: 'HELD', currentStep: 'ORDER_HOLD', cartId: 'cart-1' }, isLoading: false, error: null });
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-1');
    });

    it('says the order was not approved when the operator rejected the held order', () => {
        renderPage({
            data: { status: 'FAILED', currentStep: 'ORDER_HOLD', orderId: 'order-held-1', failureReason: 'CREDIT_REVIEW_REJECTED' },
            isLoading: false, error: null,
        });
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('Your order was not approved');
        expect(alert).toHaveTextContent(/Nothing was reserved or charged/);
        expect(alert).not.toHaveTextContent('Order processing failed');
        expect(within(alert).getByRole('link', { name: 'Modify Cart' })).toHaveAttribute('href', '/order/cart');
    });

    it('says the order is no longer under review when the review ended in a conflict', () => {
        renderPage({
            data: { status: 'FAILED', currentStep: 'ORDER_HOLD', orderId: 'order-held-1', failureReason: 'CREDIT_REVIEW_CONFLICT' },
            isLoading: false, error: null,
        });
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('Your order is no longer under review');
        expect(alert).toHaveTextContent(/cancelled or already decided/);
        expect(alert).toHaveTextContent(/Check your orders/);
        expect(alert).not.toHaveTextContent('Order processing failed');
        expect(alert).not.toHaveTextContent('not approved');
    });

    it('says the item was unavailable when the inventory could not be reserved', () => {
        renderPage({ data: { status: 'FAILED', currentStep: 'INVENTORY', failureReason: 'INVENTORY_UNAVAILABLE' }, isLoading: false, error: null });
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('An item in your order is not available');
        expect(alert).toHaveTextContent(/Nothing was charged/);
        expect(alert).not.toHaveTextContent('Order processing failed');
    });

    it('says the payment could not be completed without any provider detail', () => {
        renderPage({ data: { status: 'FAILED', currentStep: 'PAYMENT', failureReason: 'PAYMENT_FAILED' }, isLoading: false, error: null });
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('Your payment could not be completed');
        expect(alert).toHaveTextContent(/Nothing was charged/);
        expect(alert).not.toHaveTextContent('Order processing failed');
    });

    it.each([
        ['AmountAboveThreshold', 'Your payment could not be completed', /above what we can take as a single payment/],
        ['PaymentMethodDeclined', 'Your payment method was declined', /Try another payment method/],
        ['BillingAccountNotFound', 'We could not find a billing account', /Contact support to set up billing/],
        ['BillingAccountNotActive', 'Your billing account is not active', /Contact support/],
        ['InvalidAmount', 'We could not process your order', /work out what to charge/],
        ['SagaVoided', 'Your order had already been cancelled', /cancelled before the payment was processed/],
    ])('says why for the %s decline, without internal detail', (declineReason, title, body) => {
        renderPage({ data: { status: 'FAILED', currentStep: 'PAYMENT', failureReason: 'PAYMENT_FAILED', declineReason }, isLoading: false, error: null });
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent(title);
        expect(alert).toHaveTextContent(body);
        expect(alert).toHaveTextContent(/nothing was charged/i);
        expect(alert).not.toHaveTextContent(declineReason);
        expect(alert).not.toHaveTextContent(/1000|threshold|acct|account id/i);
        expect(alert).not.toHaveTextContent('Order processing failed');
    });

    it.each(['IdempotencyKeyReused', 'InvalidRequest', 'SomethingNew', 'constructor', ''])(
        'keeps the generic payment text for the unlisted decline reason "%s"',
        (declineReason) => {
            renderPage({ data: { status: 'FAILED', currentStep: 'PAYMENT', failureReason: 'PAYMENT_FAILED', declineReason }, isLoading: false, error: null });
            const alert = screen.getByRole('alert');
            expect(alert).toHaveTextContent('Your payment could not be completed');
            expect(alert).toHaveTextContent(/Check your payment details/);
        },
    );

    it('ignores a decline reason on a saga that did not fail on its payment', () => {
        renderPage({ data: { status: 'FAILED', currentStep: 'INVENTORY', failureReason: 'INVENTORY_UNAVAILABLE', declineReason: 'SagaVoided' }, isLoading: false, error: null });
        expect(screen.getByRole('alert')).toHaveTextContent('An item in your order is not available');
    });

    it('does not tell the customer to check payment details when no payment was attempted', () => {
        renderPage({ data: { status: 'FAILED', currentStep: 'PAYMENT', failureReason: 'PAYMENT_NOT_ATTEMPTED' }, isLoading: false, error: null });
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('We could not process your order');
        expect(alert).toHaveTextContent(/Nothing was charged/);
        expect(alert).not.toHaveTextContent(/payment details/);
        expect(alert).not.toHaveTextContent('Order processing failed');
    });

    it.each([
        ['PaymentMethodMissing', 'We did not receive a payment method', /Go back to checkout, add a payment method/],
        ['PaymentMethodInvalid', 'We could not use your payment method', /Go back to checkout, add it again/],
    ])('tells the customer to add the payment method again for a %s refusal, with nothing charged', (declineReason, title, body) => {
        renderPage({ data: { status: 'FAILED', currentStep: 'PAYMENT', failureReason: 'PAYMENT_NOT_ATTEMPTED', declineReason }, isLoading: false, error: null });
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent(title);
        expect(alert).toHaveTextContent(body);
        expect(alert).toHaveTextContent(/Nothing was charged/);
        expect(alert).not.toHaveTextContent(declineReason);
    });

    it('keeps the cart-total text for a not-attempted saga with an unlisted reason', () => {
        renderPage({ data: { status: 'FAILED', currentStep: 'PAYMENT', failureReason: 'PAYMENT_NOT_ATTEMPTED', declineReason: 'constructor' }, isLoading: false, error: null });
        expect(screen.getByRole('alert')).toHaveTextContent(/work out what to charge/);
    });

    it('keeps the generic failure for a saga that failed without a review reason', () => {
        renderPage({ data: { status: 'FAILED', currentStep: 'PAYMENT' }, isLoading: false, error: null });
        expect(screen.getByRole('alert')).toHaveTextContent('Order processing failed');
    });

    it('keeps the generic failure for another failure reason', () => {
        renderPage({ data: { status: 'FAILED', currentStep: 'INIT', failureReason: 'CREDIT_DECLINED' }, isLoading: false, error: null });
        expect(screen.getByRole('alert')).toHaveTextContent('Order processing failed');
    });

    it('does not use the review reasons for a saga that is not failed', () => {
        renderPage({ data: { status: 'HELD', currentStep: 'ORDER_HOLD', failureReason: 'CREDIT_REVIEW_REJECTED' }, isLoading: false, error: null });
        expect(screen.queryByText('Your order was not approved')).not.toBeInTheDocument();
    });

    it('refetches the saga status when a live event arrives, and not before', () => {
        const refetch = vi.fn();
        vi.mocked(api.useSagaStatus).mockReturnValue({
            data: { status: 'PROCESSING' },
            isLoading: false,
            refetch,
        } as unknown as ReturnType<typeof api.useSagaStatus>);
        const view = () => (
            <MemoryRouter initialEntries={['/order/status/saga1']}>
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                </Routes>
            </MemoryRouter>
        );

        const { rerender } = render(view());
        expect(refetch).not.toHaveBeenCalled();

        const events: LiveEvent[] = [{ sagaId: 'saga1' }];
        vi.mocked(useEventsWebSocket).mockReturnValue({ events, status: 'live', isConnected: true });
        rerender(view());
        expect(refetch).toHaveBeenCalledTimes(1);
    });

    it('ignores live events of other sagas or without a sagaId, and refetches for its own', () => {
        const refetch = vi.fn();
        vi.mocked(api.useSagaStatus).mockReturnValue({
            data: { status: 'PROCESSING' },
            isLoading: false,
            refetch,
        } as unknown as ReturnType<typeof api.useSagaStatus>);
        const view = () => (
            <MemoryRouter initialEntries={['/order/status/saga1']}>
                <Routes>
                    <Route path="/order/status/:sagaId" element={<OrderStatusPage />} />
                </Routes>
            </MemoryRouter>
        );
        vi.mocked(useEventsWebSocket).mockReturnValue({ events: [], status: 'live', isConnected: true });
        const { rerender } = render(view());

        const other: LiveEvent[] = [{ sagaId: 'saga2', status: 'PROCESSING' }, { orderId: 'o1' }];
        vi.mocked(useEventsWebSocket).mockReturnValue({ events: other, status: 'live', isConnected: true });
        rerender(view());
        expect(refetch).not.toHaveBeenCalled();

        const own: LiveEvent[] = [{ sagaId: 'saga2' }, { sagaId: 'saga1', status: 'COMPLETED' }, ...other];
        vi.mocked(useEventsWebSocket).mockReturnValue({ events: own, status: 'live', isConnected: true });
        rerender(view());
        expect(refetch).toHaveBeenCalledTimes(1);
    });

    it('shows an error state with Retry and a link back to the cart when the status fails to load', async () => {
        const refetch = vi.fn();
        renderPage({ data: undefined, isLoading: false, error: new Error('Network Error'), refetch });
        expect(screen.getByRole('alert')).toHaveTextContent('Could not load order status. Check your internet connection and try again.');
        await userEvent.click(screen.getByRole('button', { name: 'Retry' }));
        expect(refetch).toHaveBeenCalledTimes(1);
        expect(screen.getByRole('link', { name: 'Back to Cart' })).toHaveAttribute('href', '/order/cart');
    });

    it('clears the stored cart id once its saga is COMPLETED', () => {
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        renderPage({ data: { status: 'COMPLETED', cartId: 'cart-1', orderId: 'o1' }, isLoading: false, error: null });
        expect(localStorage.getItem(CART_ID_KEY)).toBeNull();
    });

    it('removes the remembered qualified address once the order is COMPLETED, even if the cart id is no longer current', () => {
        const addr = { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' };
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        saveQualifiedService('cart-2', addr, 'o1', 'Fibre 500');
        localStorage.setItem(CART_ID_KEY, 'cart-2');
        renderPage({ data: { status: 'COMPLETED', cartId: 'cart-1', orderId: 'o1' }, isLoading: false, error: null });
        expect(getQualifiedLines('cart-1')).toEqual({});
        expect(getQualifiedLines('cart-2')).not.toEqual({});
    });

    // By design: a failed, timed-out or cancelled order keeps the snapshot (and the cart id) so "Modify Cart"
    // still shows the items with their address. Only COMPLETED drops it. Do not "tidy" this into a clear.
    it.each(['FAILED', 'TIMED_OUT', 'CANCELLED', 'IN_PROGRESS'])('keeps the remembered qualified address and cart id while the saga is %s', (status) => {
        saveQualifiedService('cart-1', { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, 'o1', 'Fibre 500');
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        renderPage({ data: { status, cartId: 'cart-1', currentStep: 'PAYMENT' }, isLoading: false, error: null });
        expect(getQualifiedLines('cart-1')).not.toEqual({});
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-1');
    });

    it('keeps a newer stored cart id when an older saga completes', () => {
        localStorage.setItem(CART_ID_KEY, 'cart-2');
        renderPage({ data: { status: 'COMPLETED', cartId: 'cart-1', orderId: 'o1' }, isLoading: false, error: null });
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-2');
    });

    it.each(['FAILED', 'TIMED_OUT', 'IN_PROGRESS'] as const)('keeps the stored cart id while the saga is %s', (status) => {
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        renderPage({ data: { status, cartId: 'cart-1', currentStep: 'PAYMENT' }, isLoading: false, error: null });
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-1');
    });

    it('announces the current step in a polite live region', () => {
        renderPage({ data: { status: 'IN_PROGRESS', currentStep: 'PAYMENT' }, isLoading: false, error: null });
        const region = screen.getByTestId('step-live-region');
        expect(region).toHaveAttribute('aria-live', 'polite');
        expect(region).toHaveTextContent('Payment step in progress.');
    });
});
