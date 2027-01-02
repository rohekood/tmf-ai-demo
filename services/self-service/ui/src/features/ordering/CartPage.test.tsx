import { describe, it, expect, vi, beforeEach } from 'vitest';
import { fireEvent, render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import CartPage from './CartPage';
import { useQueryClient } from '@tanstack/react-query';
import * as api from './api';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider';

vi.mock('../recommendations/RecommendationsSection', () => ({
    RecommendationsSection: ({ excludeOfferingIds }: { excludeOfferingIds: string[] }) => <div data-testid="recs">{excludeOfferingIds.join(',')}</div>,
}));

vi.mock('./api', () => ({
    useCart: vi.fn(),
    useRemoveCartItem: vi.fn(),
}));

const catalog = vi.hoisted(() => ({ offerings: undefined as { id: string; name: string }[] | undefined }));
vi.mock('../catalog/api', () => ({ useOfferings: () => ({ data: catalog.offerings }) }));

vi.mock('@tanstack/react-query', async () => {
    const actual = await vi.importActual('@tanstack/react-query');
    return {
        ...actual,
        useQueryClient: vi.fn(() => ({
            invalidateQueries: vi.fn(),
        })),
    };
});

const mockNavigate = vi.fn();
vi.mock('react-router-dom', async () => {
    const actual = await vi.importActual('react-router-dom');
    return {
        ...actual,
        useNavigate: () => mockNavigate,
    };
});

beforeEach(() => {
    vi.clearAllMocks();
    catalog.offerings = undefined;
    localStorage.setItem('cartId', 'test-cart-id');
    vi.mocked(api.useRemoveCartItem).mockReturnValue({ mutate: vi.fn(), isPending: false } as unknown as ReturnType<typeof api.useRemoveCartItem>);
});

describe('CartPage', () => {
    it('renders loading state', () => {
        vi.mocked(api.useCart).mockReturnValue({ isLoading: true } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CartPage /></NotificationProvider>
            </MemoryRouter>
        );
        expect(screen.getByText('Loading cart...')).toBeInTheDocument();
    });

    it('renders empty cart message', () => {
        vi.mocked(api.useCart).mockReturnValue({
            data: { items: [] },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CartPage /></NotificationProvider>
            </MemoryRouter>
        );

        expect(screen.getByText('Your cart is empty.')).toBeInTheDocument();
    });

    it('offers recommendations, leaving out what is already in the cart', () => {
        vi.mocked(api.useCart).mockReturnValue({
            data: { id: 'c1', items: [{ id: 'i1', offeringId: 'o-1', name: 'A', quantity: 1 }, { id: 'i2', offeringId: 'o-2', name: 'B', quantity: 1 }] },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);
        render(<MemoryRouter><NotificationProvider><CartPage /></NotificationProvider></MemoryRouter>);
        expect(screen.getByTestId('recs')).toHaveTextContent('o-1,o-2');
    });

    it('names a line without a name from the catalog, and falls back to its id when the catalog has no such offering', () => {
        catalog.offerings = [{ id: 'o-router', name: 'Wifi 6 Router' }];
        vi.mocked(api.useCart).mockReturnValue({
            data: { id: 'c1', items: [{ id: 'i1', offeringId: 'o-router', quantity: 1 }, { id: 'i2', offeringId: 'o-gone', quantity: 1 }, { id: 'i3', offeringId: 'o-router', name: 'Session name', quantity: 1 }] },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);
        render(<MemoryRouter><NotificationProvider><CartPage /></NotificationProvider></MemoryRouter>);
        expect(screen.getByText('Wifi 6 Router')).toBeInTheDocument();
        expect(screen.getByText('Offering: o-gone')).toBeInTheDocument();
        expect(screen.getByText('Session name')).toBeInTheDocument();
    });

    it('offers recommendations on an empty cart, and when there is no cart at all', () => {
        vi.mocked(api.useCart).mockReturnValue({ data: null, isLoading: false } as unknown as ReturnType<typeof api.useCart>);
        render(<MemoryRouter><NotificationProvider><CartPage /></NotificationProvider></MemoryRouter>);
        expect(screen.getByText('Your cart is empty.')).toBeInTheDocument();
        expect(screen.getByTestId('recs')).toHaveTextContent('');
    });

    it('renders cart items and handles checkout navigation', async () => {
        const user = userEvent.setup();
        vi.mocked(api.useCart).mockReturnValue({
            data: {
                id: 'c1',
                items: [{ id: 'i1', name: 'Fiber Plan', quantity: 1, price: 50, currency: 'EUR' }],
                totalPrice: 50,
                currency: 'EUR'
            },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CartPage /></NotificationProvider>
            </MemoryRouter>
        );

        expect(screen.getByText('Fiber Plan')).toBeInTheDocument();
        // One line price and the total, both formatted (not `50 EUR`).
        expect(screen.getAllByText(/^€50\.00$/)).toHaveLength(2);
        expect(screen.queryByText(/50 EUR/)).not.toBeInTheDocument();

        // Test navigation
        await user.click(screen.getByRole('button', { name: /Proceed to Checkout/i }));
        expect(mockNavigate).toHaveBeenCalledWith('/order/checkout');
    });

    it('handles removing an item from the cart and invalidates query cache', async () => {
        const user = userEvent.setup();
        const mockInvalidateQueries = vi.fn();
        const { useQueryClient } = await import('@tanstack/react-query');
        vi.mocked(useQueryClient).mockReturnValue({ invalidateQueries: mockInvalidateQueries } as unknown as ReturnType<typeof useQueryClient>);

        const mockRemoveMutate = vi.fn().mockImplementation((_, options) => {
            if (options?.onSuccess) options.onSuccess();
        });

        vi.mocked(api.useCart).mockReturnValue({
            data: {
                id: 'c1',
                items: [{ id: 'i1', name: 'Fiber Plan', quantity: 1, price: 50, currency: 'EUR' }],
                totalPrice: 50,
                currency: 'EUR'
            },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        vi.mocked(api.useRemoveCartItem).mockReturnValue({
            mutate: mockRemoveMutate,
            isPending: false,
        } as unknown as ReturnType<typeof api.useRemoveCartItem>);

        render(
            <MemoryRouter>
                <NotificationProvider><CartPage /></NotificationProvider>
            </MemoryRouter>
        );

        await user.click(screen.getByRole('button', { name: /Remove/i }));
        
        expect(mockRemoveMutate).toHaveBeenCalledWith(
            { cartId: 'test-cart-id', itemId: 'i1' },
            expect.any(Object)
        );
        expect(mockInvalidateQueries).toHaveBeenCalledWith({ queryKey: ['cart', 'test-cart-id'] });
    });
    
    it('navigates to browse services when cart is empty', async () => {
        const user = userEvent.setup();
        vi.mocked(api.useCart).mockReturnValue({
            data: { items: [] },
            isLoading: false,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CartPage /></NotificationProvider>
            </MemoryRouter>
        );

        await user.click(screen.getByRole('button', { name: /Browse Services/i }));
        expect(mockNavigate).toHaveBeenCalledWith('/order/qualify');
    });

    it('shows an error state with Retry and a way to Check Availability when the cart fails to load', async () => {
        const user = userEvent.setup();
        const refetch = vi.fn();
        vi.mocked(api.useCart).mockReturnValue({
            isLoading: false,
            error: new Error('Request failed with status code 500'),
            refetch,
        } as unknown as ReturnType<typeof api.useCart>);

        render(
            <MemoryRouter>
                <NotificationProvider><CartPage /></NotificationProvider>
            </MemoryRouter>
        );

        expect(screen.getByRole('alert')).toHaveTextContent('Could not load cart');
        await user.click(screen.getByRole('button', { name: 'Retry' }));
        expect(refetch).toHaveBeenCalledTimes(1);
        expect(screen.getByRole('link', { name: 'Check Availability' })).toHaveAttribute('href', '/order/qualify');
    });

    describe('when removing an item fails', () => {
        const invalidateQueries = vi.fn();
        const renderAndRemove = async (error: unknown) => {
            const user = userEvent.setup();
            const mutate = vi.fn().mockImplementation((_, options) => options.onError(error));
            vi.mocked(api.useRemoveCartItem).mockReturnValue({ mutate, isPending: false } as unknown as ReturnType<typeof api.useRemoveCartItem>);
            vi.mocked(useQueryClient).mockReturnValue({ invalidateQueries } as unknown as ReturnType<typeof useQueryClient>);
            vi.mocked(api.useCart).mockReturnValue({
                data: { id: 'c1', items: [{ id: 'i1', name: 'Fiber Plan', quantity: 1, price: 50, currency: 'EUR' }], totalPrice: 50, currency: 'EUR' },
                isLoading: false,
            } as unknown as ReturnType<typeof api.useCart>);
            render(<MemoryRouter><NotificationProvider><CartPage /></NotificationProvider></MemoryRouter>);
            await user.click(screen.getByRole('button', { name: 'Remove' }));
        };
        const gone = 'Could not remove the item: your cart no longer exists or has expired. Use Browse Services to start a new cart.';

        // The BFF's real 404 body (shopping-cart NOT_FOUND through writeRPCFailure).
        const notFoundBody = { error: 'cart not found', correlationId: '6f1c1d0e-0000-4000-8000-000000000001' };

        it('404: shows the cart-gone message, not the BFF body, and does not blame the item', async () => {
            await renderAndRemove({ response: { status: 404, data: notFoundBody } });
            expect(screen.getByText(gone)).toBeInTheDocument();
            expect(screen.queryByText('cart not found')).not.toBeInTheDocument();
            expect(screen.queryByText(/item was not found/)).not.toBeInTheDocument();
        });

        it('404 with an empty body shows the same message', async () => {
            await renderAndRemove({ response: { status: 404 } });
            expect(screen.getByText(gone)).toBeInTheDocument();
        });

        it('404: refetches the cart so the stale lines clear', async () => {
            invalidateQueries.mockClear();
            await renderAndRemove({ response: { status: 404, data: notFoundBody } });
            expect(invalidateQueries).toHaveBeenCalledWith({ queryKey: ['cart', 'test-cart-id'] });
        });

        it('504: shows the BFF reason without the raw correlation id and leaves the cart query alone', async () => {
            invalidateQueries.mockClear();
            const reason = 'Failed to remove cart item: the service did not respond in time. Reference: 6f1c1d0e-0000-4000-8000-000000000002';
            await renderAndRemove({ response: { status: 504, data: { error: reason, correlationId: '6f1c1d0e-0000-4000-8000-000000000002' } } });
            expect(screen.getByText('Failed to remove cart item: the service did not respond in time.')).toBeInTheDocument();
            expect(screen.queryByText(/Reference|6f1c1d0e/)).not.toBeInTheDocument();
            expect(invalidateQueries).not.toHaveBeenCalled();
        });

        it('504 with an empty body falls back to the generic server-problem text', async () => {
            await renderAndRemove({ response: { status: 504 } });
            expect(screen.getByText('Could not remove the item because of a server problem. Please try again in a moment.')).toBeInTheDocument();
        });
    });

    const taxedCart = {
        id: 'c1',
        status: 'Active',
        items: [{ id: 'i1', name: 'Fiber Plan', quantity: 1, price: 79.9, currency: 'EUR' }],
        totalPrice: 95.88,
        netAmount: 79.9,
        taxAmount: 15.98,
        taxRate: 0.2,
        currency: 'EUR',
    };
    const renderCart = (data: unknown) => {
        vi.mocked(api.useCart).mockReturnValue({ data, isLoading: false } as unknown as ReturnType<typeof api.useCart>);
        render(
            <MemoryRouter>
                <NotificationProvider><CartPage /></NotificationProvider>
            </MemoryRouter>
        );
    };

    it('shows net, tax and the gross total, which is the amount checkout pays', () => {
        renderCart(taxedCart);
        expect(screen.getByTestId('cart-net')).toHaveTextContent('€79.90');
        expect(screen.getByTestId('cart-tax')).toHaveTextContent('€15.98');
        expect(screen.getByText('Tax (20%)')).toBeInTheDocument();
        expect(screen.getByText('€95.88')).toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Proceed to Checkout/i })).toBeEnabled();
    });

    describe('one-time fee', () => {
        const fee = { amount: 59.99, netAmount: 49.99, taxAmount: 10, taxRate: 0.2, currency: 'EUR' };
        const feeCart = {
            ...taxedCart,
            items: [{ ...taxedCart.items[0], name: 'Fiber Internet 500 Installed', oneTime: fee }],
            oneTime: fee,
        };

        it('shows the fee as its own line next to the monthly total, and labels the total per month', () => {
            renderCart(feeCart);
            expect(screen.getByText('Total per month')).toBeInTheDocument();
            expect(screen.getByText('€95.88')).toBeInTheDocument();
            expect(screen.getByTestId('cart-onetime-gross')).toHaveTextContent('€59.99');
            expect(screen.getByTestId('cart-onetime-net')).toHaveTextContent('€49.99');
            expect(screen.getByTestId('cart-onetime-tax')).toHaveTextContent('€10.00');
            expect(screen.getByText(/charged with first bill/i)).toBeInTheDocument();
            expect(screen.getByTestId('item-onetime')).toHaveTextContent('+ €59.99 one-time install fee');
        });

        it('shows the fee in its own currency', () => {
            renderCart({ ...feeCart, oneTime: { ...fee, currency: 'USD' } });
            expect(screen.getByTestId('cart-onetime-gross')).toHaveTextContent('US$59.99');
            expect(screen.getByText('€95.88')).toBeInTheDocument();
        });

        it('has no fee line for a cart without a fee, and still labels the total per month', () => {
            renderCart(taxedCart);
            expect(screen.queryByTestId('cart-onetime')).not.toBeInTheDocument();
            expect(screen.queryByTestId('item-onetime')).not.toBeInTheDocument();
            expect(screen.getByText('Total per month')).toBeInTheDocument();
        });
    });

    it('hides the tax lines when the cart has no tax (inline pricing)', () => {
        renderCart({ ...taxedCart, netAmount: 79.9, taxAmount: 0, taxRate: 0, totalPrice: 79.9 });
        expect(screen.queryByTestId('cart-tax')).not.toBeInTheDocument();
        expect(screen.queryByTestId('cart-net')).not.toBeInTheDocument();
        expect(screen.getAllByText('€79.90')).toHaveLength(2);
    });

    it('shows a pricing state and disables checkout while the cart is Pricing', () => {
        renderCart({ ...taxedCart, status: 'Pricing', totalPrice: 0, netAmount: 0, taxAmount: 0, items: [{ ...taxedCart.items[0], price: 0 }] });
        expect(screen.getByRole('status')).toHaveTextContent('Pricing your cart');
        expect(screen.getByRole('button', { name: /Proceed to Checkout/i })).toBeDisabled();
        expect(screen.queryByText(/^Total/)).not.toBeInTheDocument();
        expect(screen.queryByTestId('cart-onetime')).not.toBeInTheDocument();
        expect(screen.queryByText('€0.00')).not.toBeInTheDocument();
    });

    it('explains the disabled Proceed to Checkout button through aria-describedby while Pricing', () => {
        renderCart({ ...taxedCart, status: 'Pricing', totalPrice: 0, items: [{ ...taxedCart.items[0], price: 0 }] });
        const button = screen.getByRole('button', { name: /Proceed to Checkout/i });
        expect(button).toHaveAccessibleDescription(/Pricing your cart/);
    });

    it('does not describe the button once the cart is priced', () => {
        renderCart(taxedCart);
        expect(screen.getByRole('button', { name: /Proceed to Checkout/i })).not.toHaveAttribute('aria-describedby');
    });

    it('shows the timeout message and a Retry that polls again when Pricing takes too long', () => {
        const retryPricing = vi.fn();
        vi.mocked(api.useCart).mockReturnValue({
            data: { ...taxedCart, status: 'Pricing', totalPrice: 0 }, isLoading: false, pricingTimedOut: true, retryPricing,
        } as unknown as ReturnType<typeof api.useCart>);
        render(<MemoryRouter><NotificationProvider><CartPage /></NotificationProvider></MemoryRouter>);
        expect(screen.getByRole('status')).toHaveTextContent('taking longer than expected');
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
        expect(retryPricing).toHaveBeenCalledTimes(1);
        expect(screen.getByRole('button', { name: /Proceed to Checkout/i })).toBeDisabled();
    });
});
