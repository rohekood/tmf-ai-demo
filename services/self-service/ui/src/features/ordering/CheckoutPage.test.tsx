import { describe, it, expect, vi, beforeEach } from 'vitest';
import { act, fireEvent, render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import CheckoutPage from './CheckoutPage';
import * as api from './api';
import { CART_ID_KEY, clearAllQualifiedServices, removeQualifiedService, saveQualifiedService } from './storage';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'

vi.mock('./api', () => ({
    useCheckout: vi.fn(),
    useCart: vi.fn(),
    usePaymentConfig: vi.fn(),
}));

// The BFF's capture config (GET /api/payment/config): the mock capture unless a test says otherwise.
const mockPaymentConfig = (overrides: Record<string, unknown> = {}) =>
    vi.mocked(api.usePaymentConfig).mockReturnValue({
        data: { provider: 'mock', publishableKey: '', mock: true },
        isLoading: false,
        isError: false,
        refetch: vi.fn(),
        ...overrides,
    } as unknown as ReturnType<typeof api.usePaymentConfig>);

// The customer gives a test card to the mock hosted capture; the page then holds the token it issued.
const giveTestCard = async (user: ReturnType<typeof userEvent.setup>) =>
    user.click(screen.getByRole('button', { name: 'Use this card' }));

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
        mockPaymentConfig();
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

        // Choosing another test card is possible before one is captured.
        const mastercard = screen.getByRole('radio', { name: /Mastercard/i });
        await user.click(mastercard);
        expect(mastercard).toBeChecked();
    });

    it('offers the capture the BFF names, says it is a test, and has no demo wording or fixed token', () => {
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

        const group = screen.getByRole('group', { name: 'Test card' });
        const radios = within(group).getAllByRole('radio');
        expect(radios.map((r) => r.getAttribute('value'))).toEqual(['visa', 'mastercard', 'declined']);
        expect(group).toHaveAccessibleDescription(/Test mode: .* No real card is used and nothing is charged/);
        expect(screen.queryByText(/Demo payment/i)).not.toBeInTheDocument();
        expect(screen.queryByRole('radio', { name: /PayPal|Credit Card/ })).not.toBeInTheDocument();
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

        // Nothing can be placed until the hosted capture has handed back a token.
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
        await giveTestCard(user);
        expect(screen.getByRole('status')).toHaveTextContent('Payment method ready: Visa ending 4242.');
        await user.click(screen.getByRole('button', { name: /Place Order/i }));

        expect(api.useCart).toHaveBeenCalledWith('cart-1');
        expect(mockMutate).toHaveBeenCalledWith(
            {
                cartId: 'cart-1',
                customerId: 'cust-123',
                // The provider's token (the mock issues test ones), never a constant and never card data.
                paymentDetails: { method: 'card', token: expect.stringMatching(/^tok_mock_visa_4242_[0-9a-f]{8}$/) },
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
    const addr = { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' };
    const other = { street: 'Side Rd', number: '2', city: 'Tartu', zip: '50050' };
    const line = (offeringId: string, name: string) => ({ id: `i-${offeringId}`, offeringId, name, quantity: 1, price: 10, currency: 'EUR' });
    const renderPage = (items: ReturnType<typeof line>[] = []) => {
        vi.mocked(api.useCheckout).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({
            data: { items, totalPrice: 0, currency: 'EUR' },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);
        const view = render(
            <MemoryRouter>
                <NotificationProvider><CheckoutPage /></NotificationProvider>
            </MemoryRouter>
        );
        return { view, summary: document.querySelector('.checkout-summary') as HTMLElement };
    };

    beforeEach(() => {
        localStorage.clear();
        sessionStorage.clear();
        clearAllQualifiedServices();
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        mockPaymentConfig();
    });

    it('describes the payment group with the test-mode note', () => {
        renderPage();
        const group = screen.getByRole('group', { name: 'Test card' });
        expect(group).toHaveAccessibleDescription(/nothing is charged/);
    });

    it('shows the qualified address and services of the lines in the cart', () => {
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        saveQualifiedService('cart-1', addr, 'o2', 'Static IP');
        const { summary } = renderPage([line('o1', 'Fibre 500'), line('o2', 'Static IP')]);
        expect(within(summary).getByText('Main St 10, 10001 Tallinn')).toBeInTheDocument();
        expect(within(summary).getByText('Fibre 500, Static IP')).toBeInTheDocument();
    });

    it('shows no row for an item that was removed from the cart', () => {
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        saveQualifiedService('cart-1', other, 'o2', 'Fibre 1000');
        const { summary } = renderPage([line('o2', 'Fibre 1000')]);
        expect(within(summary).queryByText('Main St 10, 10001 Tallinn')).not.toBeInTheDocument();
        expect(within(summary).queryByText('Fibre 500')).not.toBeInTheDocument();
        expect(within(summary).getByText('Side Rd 2, 50050 Tartu')).toBeInTheDocument();
    });

    it('shows each address with its own service for a mixed cart, never one address for all', () => {
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        saveQualifiedService('cart-1', other, 'o2', 'Fibre 1000');
        const { summary } = renderPage([line('o1', 'Fibre 500'), line('o2', 'Fibre 1000')]);
        const groups = summary.querySelectorAll('dl.summary-qualified');
        expect(groups).toHaveLength(2);
        expect(groups[0]).toHaveTextContent('Service addressMain St 10, 10001 TallinnQualified serviceFibre 500');
        expect(groups[1]).toHaveTextContent('Service addressSide Rd 2, 50050 TartuQualified serviceFibre 1000');
    });

    it('does not label an add-on that has no qualification data', () => {
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        const { summary } = renderPage([line('o1', 'Fibre 500'), line('addon', 'Static IP')]);
        const dl = summary.querySelector('dl.summary-qualified') as HTMLElement;
        expect(dl).toHaveTextContent('Fibre 500');
        expect(dl).not.toHaveTextContent('Static IP');
    });

    it('omits the qualified block when nothing was remembered for this cart', () => {
        saveQualifiedService('other-cart', other, 'o1', 'Nope');
        renderPage([line('o1', 'Nope')]);
        expect(screen.queryByText('Service address')).not.toBeInTheDocument();
    });

    it('shows no qualified block while the cart has not loaded', () => {
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        vi.mocked(api.useCheckout).mockReturnValue({ mutate: vi.fn(), isPending: false } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({ data: undefined, isLoading: false } as unknown as ReturnType<typeof api.useCart>);
        render(<MemoryRouter><NotificationProvider><CheckoutPage /></NotificationProvider></MemoryRouter>);
        expect(screen.queryByText('Service address')).not.toBeInTheDocument();
    });

    it.each([
        ['not json', '{oops'],
        ['null', 'null'],
        ['wrong shape (old per-cart record)', JSON.stringify({ address: addr, services: ['Fibre 500'] })],
        ['lines is not an object map', JSON.stringify({ lines: 'x' })],
        ['address fields of the wrong type', JSON.stringify({ lines: { o1: { address: { street: 1, number: 2, city: 3, zip: 4 }, service: 'Fibre 500' } } })],
        ['service missing', JSON.stringify({ lines: { o1: { address: addr } } })],
    ])('hides the qualified block, hint and nothing else when the stored data is malformed (%s)', (_n, raw) => {
        sessionStorage.setItem('qualifiedService:cart-1', raw);
        const { summary } = renderPage([line('o1', 'Fibre 500')]);
        expect(within(summary).queryByText('Service address')).not.toBeInTheDocument();
        expect(summary.querySelector('.summary-qualified-hint')).toBeNull();
        expect(within(summary).getByText(/Fibre 500 \(x1\)/)).toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeEnabled();
    });

    it('says so, quietly, when an offering was added for more than one address', () => {
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        saveQualifiedService('cart-1', other, 'o1', 'Fibre 500');
        saveQualifiedService('cart-1', addr, 'o2', 'Static IP');
        const { summary } = renderPage([line('o1', 'Fibre 500'), line('o2', 'Static IP')]);
        const hint = summary.querySelector('.summary-qualified-hint') as HTMLElement;
        expect(hint).toHaveClass('field-hint');
        expect(hint).toHaveTextContent('Added for more than one address: Fibre 500. No address is shown for these.');
        // the unambiguous line keeps its block
        expect(summary.querySelectorAll('dl.summary-qualified')).toHaveLength(1);
        expect(within(summary).getByText('Static IP')).toBeInTheDocument();
    });

    it('shows no hint when an ambiguous line is no longer in the cart', () => {
        saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500');
        saveQualifiedService('cart-1', other, 'o1', 'Fibre 500');
        const { summary } = renderPage([line('o2', 'Static IP')]);
        expect(summary.querySelector('.summary-qualified-hint')).toBeNull();
    });

    it('follows the stored snapshot while the page is open (save, storage event, remove)', () => {
        const { summary } = renderPage([line('o1', 'Fibre 500')]);
        expect(within(summary).queryByText('Service address')).not.toBeInTheDocument();
        act(() => { saveQualifiedService('cart-1', addr, 'o1', 'Fibre 500'); });
        expect(within(summary).getByText('Main St 10, 10001 Tallinn')).toBeInTheDocument();
        act(() => { removeQualifiedService('cart-1'); });
        expect(within(summary).queryByText('Service address')).not.toBeInTheDocument();
        act(() => {
            sessionStorage.setItem('qualifiedService:cart-1', JSON.stringify({ lines: { o1: { address: other, service: 'Fibre 1000' } } }));
            window.dispatchEvent(new StorageEvent('storage', { key: 'qualifiedService:cart-1' }));
        });
        expect(within(summary).getByText('Side Rd 2, 50050 Tartu')).toBeInTheDocument();
        act(() => { clearAllQualifiedServices(); });
        expect(within(summary).queryByText('Service address')).not.toBeInTheDocument();
    });

    describe('tax and pricing', () => {
        const mountWith = (cart: unknown) => {
            const mutate = vi.fn();
            vi.mocked(api.useCheckout).mockReturnValue({ mutate, isPending: false } as unknown as ReturnType<typeof api.useCheckout>);
            vi.mocked(api.useCart).mockReturnValue({ data: cart, isLoading: false } as unknown as ReturnType<typeof api.useCart>);
            render(
                <MemoryRouter>
                    <NotificationProvider><CheckoutPage /></NotificationProvider>
                </MemoryRouter>
            );
            return mutate;
        };
        const item = { id: '1', name: 'Fibre 500', quantity: 1, price: 79.9, currency: 'EUR' };

        it('shows net, tax and the gross total in the order summary', () => {
            mountWith({ status: 'Active', items: [item], totalPrice: 95.88, netAmount: 79.9, taxAmount: 15.98, taxRate: 0.2, currency: 'EUR' });
            expect(screen.getByTestId('cart-net')).toHaveTextContent('€79.90');
            expect(screen.getByTestId('cart-tax')).toHaveTextContent('€15.98');
            expect(screen.getByText('€95.88')).toBeInTheDocument();
            // Something to pay and no payment method captured yet.
            expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
        });

        it('shows the one-time fee as its own line, the total per month, and an item fee', () => {
            const fee = { amount: 59.99, netAmount: 49.99, taxAmount: 10, taxRate: 0.2, currency: 'EUR' };
            mountWith({
                status: 'Active', items: [{ ...item, oneTime: fee }], totalPrice: 95.88, netAmount: 79.9,
                taxAmount: 15.98, taxRate: 0.2, currency: 'EUR', oneTime: fee,
            });
            expect(screen.getByText('Total per month')).toBeInTheDocument();
            expect(screen.getByTestId('cart-onetime-gross')).toHaveTextContent('€59.99');
            expect(screen.getByTestId('cart-onetime-net')).toHaveTextContent('€49.99');
            expect(screen.getByTestId('item-onetime')).toHaveTextContent('one-time install fee');
            expect(screen.getByText(/charged with first bill/i)).toBeInTheDocument();
        });

        it('shows the fee in its own currency', () => {
            mountWith({
                status: 'Active', items: [item], totalPrice: 95.88, currency: 'EUR', oneTime: { amount: 40, currency: 'USD' },
            });
            expect(screen.getByTestId('cart-onetime-gross')).toHaveTextContent('US$40.00');
        });

        it('has no fee line without a fee', () => {
            mountWith({ status: 'Active', items: [item], totalPrice: 79.9, currency: 'EUR' });
            expect(screen.queryByTestId('cart-onetime')).not.toBeInTheDocument();
            expect(screen.queryByTestId('item-onetime')).not.toBeInTheDocument();
        });

        it('hides the tax lines without tax', () => {
            mountWith({ status: 'Active', items: [item], totalPrice: 79.9, currency: 'EUR' });
            expect(screen.queryByTestId('cart-tax')).not.toBeInTheDocument();
        });

        it('shows the timeout message and Retry when Pricing takes too long', () => {
            const retryPricing = vi.fn();
            vi.mocked(api.useCheckout).mockReturnValue({ mutate: vi.fn(), isPending: false } as unknown as ReturnType<typeof api.useCheckout>);
            vi.mocked(api.useCart).mockReturnValue({
                data: { status: 'Pricing', items: [item], totalPrice: 0, currency: 'EUR' }, isLoading: false, pricingTimedOut: true, retryPricing,
            } as unknown as ReturnType<typeof api.useCart>);
            render(<MemoryRouter><NotificationProvider><CheckoutPage /></NotificationProvider></MemoryRouter>);
            expect(screen.getByRole('status')).toHaveTextContent('taking longer than expected');
            fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
            expect(retryPricing).toHaveBeenCalledTimes(1);
            expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
        });

        it('disables Place Order and does not submit while the cart is Pricing', async () => {
            const user = userEvent.setup();
            const mutate = mountWith({ status: 'Pricing', items: [{ ...item, price: 0 }], totalPrice: 0, currency: 'EUR' });
            expect(screen.getByRole('status')).toHaveTextContent('Pricing your cart');
            expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
            expect(screen.getByRole('button', { name: /Place Order/i })).toHaveAccessibleDescription(/Pricing your cart/);
            expect(screen.queryByText('€0.00')).not.toBeInTheDocument();
            // A submit that bypasses the disabled button (the form event itself) is refused while pricing,
            // even with a payment method in hand.
            await giveTestCard(user);
            fireEvent.submit(document.getElementById('checkout-form') as HTMLFormElement);
            expect(mutate).not.toHaveBeenCalled();
        });
    });
});

describe('CheckoutPage credit refusal', () => {
    const submitWith = async (err: unknown) => {
        const user = userEvent.setup();
        mockPaymentConfig();
        const mutate = vi.fn((_vars: unknown, opts: { onError: (e: unknown) => void }) => opts.onError(err));
        vi.mocked(api.useCheckout).mockReturnValue({ mutate, isPending: false } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({
            data: { items: [{ id: '1', quantity: 1, price: 10, currency: 'EUR' }], totalPrice: 10, currency: 'EUR' },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);
        render(<MemoryRouter><NotificationProvider><CheckoutPage /></NotificationProvider></MemoryRouter>);
        await giveTestCard(user);
        await user.click(screen.getByRole('button', { name: /Place Order/i }));
        return { user, mutate };
    };
    beforeEach(() => {
        localStorage.clear();
        localStorage.setItem(CART_ID_KEY, 'cart-1');
    });

    it('shows friendly reasons for a declined checkout, not the raw error', async () => {
        await submitWith({ response: { status: 422, data: { error: 'Credit check declined (ARREARS).', decision: 'declined', reasons: ['TENURE_12M', 'ARREARS'] } } });
        const alert = screen.getByRole('alert');
        expect(within(alert).getByRole('heading', { name: 'We could not place this order' })).toBeInTheDocument();
        expect(within(alert).getByText('There is an outstanding balance on your account')).toBeInTheDocument();
        expect(alert).not.toHaveTextContent('ARREARS');
        // TENURE_12M counts in the customer's favour: never shown as a cause of the refusal.
        expect(alert).not.toHaveTextContent(/TENURE|months old/);
        expect(mockNavigate).not.toHaveBeenCalled();
    });

    it('shows a declined notice and clears it on the next attempt', async () => {
        const { user, mutate } = await submitWith({ response: { status: 422, data: { decision: 'declined', reasons: [] } } });
        expect(screen.getByRole('heading', { name: 'We could not place this order' })).toBeInTheDocument();
        expect(screen.queryByText('Why:')).not.toBeInTheDocument();
        mutate.mockImplementation(() => undefined);
        await user.click(screen.getByRole('button', { name: /Place Order/i }));
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('keeps the toast for any other failure', async () => {
        await submitWith({ response: { status: 502, data: { error: 'Failed to check credit.' } } });
        expect(screen.queryByRole('heading', { name: /could not place/ })).not.toBeInTheDocument();
        expect(screen.getByText('Failed to check credit.')).toBeInTheDocument();
    });

    it('shows the error text as a toast for a currency without a credit policy (422, no decision)', async () => {
        const text = 'Credit cannot be checked in SEK: no credit policy is configured for that currency.';
        await submitWith({ response: { status: 422, data: { code: 'CREDIT_CURRENCY_UNSUPPORTED', error: text } } });
        expect(screen.queryByRole('heading', { name: /could not place/ })).not.toBeInTheDocument();
        expect(screen.getByText(text)).toBeInTheDocument();
        expect(mockNavigate).not.toHaveBeenCalled();
    });
});

describe('CheckoutPage payment method', () => {
    const paid = { items: [{ id: '1', quantity: 1, price: 10, currency: 'EUR' }], totalPrice: 10, currency: 'EUR' };
    const mount = (cart: unknown = paid, mutate = vi.fn()) => {
        vi.mocked(api.useCheckout).mockReturnValue({ mutate, isPending: false } as unknown as ReturnType<typeof api.useCheckout>);
        vi.mocked(api.useCart).mockReturnValue({ data: cart, isLoading: false } as unknown as ReturnType<typeof api.useCart>);
        render(<MemoryRouter><NotificationProvider><CheckoutPage /></NotificationProvider></MemoryRouter>);
        return mutate;
    };
    beforeEach(() => {
        localStorage.clear();
        localStorage.setItem(CART_ID_KEY, 'cart-1');
        mockNavigate.mockClear();
        mockPaymentConfig();
    });

    it('sends the token of the card that was captured last, and none for a declined card it was not given', async () => {
        const user = userEvent.setup();
        const mutate = mount();
        await giveTestCard(user);
        await user.click(screen.getByRole('radio', { name: /declined/ }));
        // Another card voids the token of the first: nothing can be placed until it is captured again.
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
        expect(screen.queryByText(/Payment method ready/)).not.toBeInTheDocument();
        await giveTestCard(user);
        await user.click(screen.getByRole('button', { name: /Place Order/i }));
        // The mock gateway's declining method id, as issued by the mock capture.
        expect(mutate.mock.calls[0][0].paymentDetails).toEqual({ method: 'card', token: 'pm-declined' });
    });

    it('asks for no payment method for a free cart and sends none', async () => {
        const user = userEvent.setup();
        const mutate = mount({ items: [{ id: '1', quantity: 1, price: 0, currency: 'EUR' }], totalPrice: 0, currency: 'EUR' });
        expect(screen.getByText(/Nothing to pay now/)).toBeInTheDocument();
        expect(screen.queryByRole('group', { name: 'Test card' })).not.toBeInTheDocument();
        await user.click(screen.getByRole('button', { name: /Place Order/i }));
        expect(mutate.mock.calls[0][0]).toEqual({ cartId: 'cart-1', customerId: 'cust-123' });
    });

    it('does not submit a paid cart without a payment method even when the form is submitted directly', () => {
        const mutate = mount();
        fireEvent.submit(document.getElementById('checkout-form') as HTMLFormElement);
        expect(mutate).not.toHaveBeenCalled();
        expect(screen.getByText('Add a payment method before placing your order.')).toBeInTheDocument();
    });

    it('starts the capture afresh when the BFF refuses the token, and keeps other failures as they are', async () => {
        const user = userEvent.setup();
        const mutate = vi.fn((_vars: unknown, opts: { onError: (e: unknown) => void }) =>
            opts.onError({ response: { status: 422, data: { code: 'PAYMENT_METHOD_INVALID', error: 'The payment method could not be used. Enter it again.' } } }));
        mount(paid, mutate);
        await user.click(screen.getByRole('radio', { name: /Mastercard/ }));
        await giveTestCard(user);
        await user.click(screen.getByRole('button', { name: /Place Order/i }));
        expect(screen.getByText('The payment method could not be used. Enter it again.')).toBeInTheDocument();
        // The capture was reset: first card selected, no method held, Place Order disabled.
        expect(screen.getByRole('radio', { name: /Visa/ })).toBeChecked();
        expect(screen.getByRole('button', { name: 'Use this card' })).toBeEnabled();
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
    });

    it('keeps the captured method after a failure that is not about the method', async () => {
        const user = userEvent.setup();
        const mutate = vi.fn((_vars: unknown, opts: { onError: (e: unknown) => void }) => opts.onError({ response: { status: 502, data: { error: 'Failed to check credit.' } } }));
        mount(paid, mutate);
        await giveTestCard(user);
        await user.click(screen.getByRole('button', { name: /Place Order/i }));
        expect(screen.getByText('Failed to check credit.')).toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeEnabled();
    });

    it('says the options are loading, and cannot be paid until they are', () => {
        mockPaymentConfig({ data: undefined, isLoading: true });
        mount();
        expect(screen.getByRole('status')).toHaveTextContent('Loading payment options');
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
    });

    it('offers a retry when the payment options cannot be loaded', async () => {
        const user = userEvent.setup();
        const refetch = vi.fn();
        mockPaymentConfig({ data: undefined, isError: true, refetch });
        mount();
        expect(screen.getByRole('alert')).toHaveTextContent('We could not load the payment options');
        await user.click(screen.getByRole('button', { name: 'Retry' }));
        expect(refetch).toHaveBeenCalledTimes(1);
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
    });

    it('does not pretend to render a provider this build has no capture for', () => {
        mockPaymentConfig({ data: { provider: 'acme-pay', publishableKey: 'pk_live_x', mock: false } });
        mount();
        expect(screen.getByRole('alert')).toHaveTextContent('Card payment is not available right now');
        expect(screen.queryByRole('group', { name: 'Test card' })).not.toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Place Order/i })).toBeDisabled();
    });
});
