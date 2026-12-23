import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import CartPage from './CartPage';
import * as api from './api';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider';

vi.mock('./api', () => ({
    useCart: vi.fn(),
    useRemoveCartItem: vi.fn(),
}));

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

    describe.each([
        [404, 'Could not remove the item. The item was not found.'],
        [504, 'Could not remove the item because of a server problem. Please try again in a moment.'],
    ])('when removing an item fails with HTTP %i', (status, message) => {
        const renderAndRemove = async (error: unknown) => {
            const user = userEvent.setup();
            const mutate = vi.fn().mockImplementation((_, options) => options.onError(error));
            vi.mocked(api.useRemoveCartItem).mockReturnValue({ mutate, isPending: false } as unknown as ReturnType<typeof api.useRemoveCartItem>);
            vi.mocked(api.useCart).mockReturnValue({
                data: { id: 'c1', items: [{ id: 'i1', name: 'Fiber Plan', quantity: 1, price: 50, currency: 'EUR' }], totalPrice: 50, currency: 'EUR' },
                isLoading: false,
            } as unknown as ReturnType<typeof api.useCart>);
            render(<MemoryRouter><NotificationProvider><CartPage /></NotificationProvider></MemoryRouter>);
            await user.click(screen.getByRole('button', { name: 'Remove' }));
        };

        it('shows a friendly error toast instead of failing silently', async () => {
            await renderAndRemove({ response: { status } });
            expect(screen.getByText(message)).toBeInTheDocument();
        });

        it('prefers the reason in the response body', async () => {
            await renderAndRemove({ response: { status, data: { error: 'cart not found' } } });
            expect(screen.getByText('cart not found')).toBeInTheDocument();
        });
    });
});
