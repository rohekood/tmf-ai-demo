import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import CheckoutPage from './CheckoutPage';
import * as api from './api';
import { CART_ID_KEY, saveQualifiedService } from './storage';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'

vi.mock('./api', () => ({
    useCheckout: vi.fn(),
    useCart: vi.fn(),
}));

vi.mock('../provisioning/useProvisioning', () => ({
    useProvisioning: () => ({ customerId: 'cust-123' }),
}));

const mockNavigate = vi.fn();
vi.mock('react-router-dom', async () => {
    const actual = await vi.importActual('react-router-dom');
    return {
        ...actual,
        useNavigate: () => mockNavigate,
    };
});

describe('CheckoutPage', () => {
    beforeEach(() => {
        localStorage.clear();
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        mockNavigate.mockClear();
        vi.mocked(api.useCart).mockReset();
        vi.mocked(api.useCheckout).mockReset();
    });

    it('shows line prices and the total as formatted money', () => {
        vi.mocked(api.useCheckout).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({
            data: {
                items: [{ id: '1', name: 'Fibre 500', quantity: 1, price: 29.9, currency: 'EUR' }],
                totalPrice: 29.9,
                currency: 'EUR',
            },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CheckoutPage /></NotificationProvider>
            </MemoryRouter>
        );

        expect(screen.getAllByText(/^€29\.90$/)).toHaveLength(2);
        expect(screen.queryByText(/29\.9 EUR/)).not.toBeInTheDocument();
    });

    it('renders checkout form', async () => {
        const user = userEvent.setup();
        vi.mocked(api.useCheckout).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({
            data: { items: [] },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CheckoutPage /></NotificationProvider>
            </MemoryRouter>
        );

        expect(screen.getByText('Checkout')).toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeInTheDocument();
        
        // Test changing payment method
        const paypalRadio = screen.getByRole('radio', { name: /PayPal/i });
        await user.click(paypalRadio);
        expect(paypalRadio).toBeChecked();
    });

    it('groups the payment radios in a labelled fieldset and states the payment is a demo', async () => {
        const user = userEvent.setup();
        vi.mocked(api.useCheckout).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({
            data: { items: [] },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CheckoutPage /></NotificationProvider>
            </MemoryRouter>
        );

        const group = screen.getByRole('group', { name: 'Payment method' });
        const radios = within(group).getAllByRole('radio');
        expect(radios.map((r) => r.getAttribute('value'))).toEqual(['credit_card', 'paypal']);
        expect(within(group).getByRole('radio', { name: 'Credit Card' })).toBeChecked();
        await user.click(within(group).getByRole('radio', { name: 'PayPal' }));
        expect(within(group).getByRole('radio', { name: 'PayPal' })).toBeChecked();

        expect(screen.getByRole('note')).toHaveTextContent(/Demo payment: no card or PayPal details are collected and nothing is charged/);
        expect(screen.getByRole('heading', { level: 2, name: 'Payment' })).toBeInTheDocument();
        expect(screen.getByRole('heading', { level: 2, name: 'Order Summary' })).toBeInTheDocument();
    });

    it('submits order and navigates to status page', async () => {
        const user = userEvent.setup();
        const mockMutate = vi.fn().mockImplementation((_, options) => {
            options.onSuccess({ sagaId: 'saga123' });
        });

        vi.mocked(api.useCheckout).mockReturnValue({
            mutate: mockMutate,
            isPending: false,
        } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({
            data: { items: [{ id: '1', quantity: 1, price: 10, currency: 'EUR' }] },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CheckoutPage /></NotificationProvider>
            </MemoryRouter>
        );

        await user.click(screen.getByRole('button', { name: /Place Order/i }));

        expect(api.useCart).toHaveBeenCalledWith('cart-1');
        expect(mockMutate).toHaveBeenCalledWith(
            {
                cartId: 'cart-1',
                customerId: 'cust-123',
                paymentDetails: { method: 'credit_card', token: 'tok_visa_demo' },
            },
            expect.anything()
        );
        expect(mockNavigate).toHaveBeenCalledWith('/order/status/saga123');
        // The checkout is asynchronous (the saga can still fail and offer "Modify Cart"),
        // so the stored cart id is kept.
        expect(localStorage.getItem(CART_ID_KEY)).toBe('cart-1');
    });

    it('shows the empty-cart state and does not load a cart without a stored cart id', () => {
        localStorage.clear();
        vi.mocked(api.useCheckout).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({
            data: undefined,
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CheckoutPage /></NotificationProvider>
            </MemoryRouter>
        );

        expect(screen.getByText('Your cart is empty.')).toBeInTheDocument();
        expect(screen.getByRole('link', { name: /Browse Services/i })).toHaveAttribute('href', '/order/qualify');
        expect(screen.queryByRole('button', { name: /Place Order/i })).not.toBeInTheDocument();
        expect(api.useCart).toHaveBeenCalledWith(undefined);
        expect(api.useCart).not.toHaveBeenCalledWith('default-cart');
    });
});

describe('CheckoutPage payment note and qualified details', () => {
    const renderPage = () => {
        vi.mocked(api.useCheckout).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({
            data: { items: [], totalPrice: 0, currency: 'EUR' },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);
        render(
            <MemoryRouter>
                <NotificationProvider><CheckoutPage /></NotificationProvider>
            </MemoryRouter>
        );
    };

    beforeEach(() => {
        localStorage.clear();
        sessionStorage.clear();
        localStorage.setItem(CART_ID_KEY, 'cart-1');
    });

    it('describes the payment group with the demo-payment note', () => {
        renderPage();
        const group = screen.getByRole('group', { name: 'Payment method' });
        expect(group).toHaveAccessibleDescription(/nothing is charged/);
    });

    it('shows the qualified address and service in the order summary', () => {
        saveQualifiedService('cart-1', { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, 'Fibre 500');
        saveQualifiedService('cart-1', { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, 'Static IP');
        renderPage();
        const summary = document.querySelector('.checkout-summary') as HTMLElement;
        expect(within(summary).getByText('Main St 10, 10001 Tallinn')).toBeInTheDocument();
        expect(within(summary).getByText('Fibre 500, Static IP')).toBeInTheDocument();
    });

    it('omits the qualified block when nothing was remembered for this cart', () => {
        saveQualifiedService('other-cart', { street: 'X', number: '1', city: 'Y', zip: 'Z' }, 'Nope');
        renderPage();
        expect(screen.queryByText('Service address')).not.toBeInTheDocument();
    });
});
