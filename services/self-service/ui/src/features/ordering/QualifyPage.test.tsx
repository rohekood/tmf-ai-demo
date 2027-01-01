import { describe, it, expect, vi, beforeEach } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import QualifyPage from './QualifyPage';
import * as api from './api';
import { NotificationProvider } from '../../design-system/components/common/ToastProvider';
import { getQualifiedLines } from './storage';

vi.mock('./api', () => ({
    useCheckQualification: vi.fn(),
    useAddCartItem: vi.fn(),
}));

const { mockLoginWithRedirect, authState } = vi.hoisted(() => ({
    mockLoginWithRedirect: vi.fn(),
    authState: { isAuthenticated: true, enabled: true },
}));
vi.mock('../../auth/context', () => ({
    useAuth: () => ({
        isAuthenticated: authState.isAuthenticated,
        isLoading: false,
        enabled: authState.enabled,
        loginWithRedirect: mockLoginWithRedirect,
        logout: vi.fn(),
        getAccessTokenSilently: vi.fn(),
        user: undefined,
    }),
}));

vi.mock('../provisioning/useProvisioning', () => ({
    useProvisioning: () => ({ customerId: 'cust-1' }),
}));

const mockNavigate = vi.fn();
vi.mock('react-router-dom', async () => {
    const actual = await vi.importActual('react-router-dom');
    return {
        ...actual,
        useNavigate: () => mockNavigate,
    };
});

const sessionWithOfferings = {
    sessionId: 'sess123',
    status: 'Qualified' as const,
    qualifiedOffers: [{
        offeringId: 'off1',
        offeringName: 'Super Fiber',
        price: { amount: 49.99, currency: 'EUR', taxIncluded: true },
        eligibility: 'QUALIFIED',
    }],
};

beforeEach(() => {
    vi.clearAllMocks();
    localStorage.clear();
    sessionStorage.clear();
    authState.isAuthenticated = true;
    authState.enabled = true;
    mockLoginWithRedirect.mockResolvedValue(undefined);
});

describe('QualifyPage', () => {
    it('renders qualification form with street, number, city, zip fields', () => {
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        expect(screen.getByText('Service Qualification')).toBeInTheDocument();
        expect(screen.getByLabelText(/Street/i)).toBeInTheDocument();
        expect(screen.getByLabelText(/Number/i)).toBeInTheDocument();
        expect(screen.getByLabelText(/City/i)).toBeInTheDocument();
        expect(screen.getByLabelText(/ZIP/i)).toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Check Availability/i })).toBeInTheDocument();
    });

    it('form validation: all fields are required', async () => {
        const user = userEvent.setup();
        const mockCheckQualify = vi.fn();
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: mockCheckQualify,
            isPending: false,
            reset: vi.fn(),
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        const streetInput = screen.getByLabelText(/Street/i);
        expect(streetInput).toBeRequired();

        const numberInput = screen.getByLabelText(/Number/i);
        expect(numberInput).toBeRequired();

        const cityInput = screen.getByLabelText(/City/i);
        expect(cityInput).toBeRequired();

        const zipInput = screen.getByLabelText(/ZIP/i);
        expect(zipInput).toBeRequired();

        await user.type(streetInput, 'Main St');
        await user.type(numberInput, '10');
        await user.type(cityInput, 'Tallinn');
        await user.type(zipInput, '10001');
        await user.click(screen.getByRole('button', { name: /Check Availability/i }));
        expect(mockCheckQualify).toHaveBeenCalledWith(
            { address: { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' } }
        );
    });

    it('on success (Qualified): renders OfferingCard list with offeringName, price, currency, Add to Cart', async () => {
        const user = userEvent.setup();
        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            if (options?.onSuccess) options.onSuccess({ cartId: 'cart-abc' });
        });

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        expect(screen.getByText('Super Fiber')).toBeInTheDocument();
        expect(screen.getByText(/^€49\.99$/)).toBeInTheDocument();

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(mockAddToCart).toHaveBeenCalledWith(
            expect.objectContaining({ customerId: 'cust-1', offeringId: 'off1', qualificationSessionId: 'sess123' }),
            expect.anything()
        );
        expect(mockNavigate).toHaveBeenCalledWith('/order/cart');
    });

    it('saves cartId to localStorage on add item success', async () => {
        const user = userEvent.setup();
        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            if (options?.onSuccess) options.onSuccess({ cartId: 'returned-cart-id' });
        });

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(localStorage.getItem('cartId')).toBe('returned-cart-id');
    });

    it('remembers the qualified address and service for the cart on add success', async () => {
        const user = userEvent.setup();
        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            options.onSuccess({ cartId: 'cart-q' });
        });
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
            variables: { address: { street: 'Qualified St', number: '7', city: 'Tartu', zip: '50050' } },
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(Object.values(getQualifiedLines('cart-q'))).toEqual([
            { address: { street: 'Qualified St', number: '7', city: 'Tartu', zip: '50050' }, service: 'Super Fiber' },
        ]);
    });

    it('falls back to the form address when the mutation has no variables', async () => {
        const user = userEvent.setup();
        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            options.onSuccess({ cartId: 'cart-f' });
        });
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );
        await user.type(screen.getByLabelText(/street/i), 'Form St');
        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        const [saved] = Object.values(getQualifiedLines('cart-f'));
        expect(saved.address.street).toBe('Form St');
        expect(saved.service).toBe('Super Fiber');
    });

    it('remembers the service when an eligible offer is added from an Unqualified result', async () => {
        const user = userEvent.setup();
        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            options.onSuccess({ cartId: 'cart-u' });
        });
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: { ...sessionWithOfferings, status: 'Unqualified' as const },
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );
        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(Object.values(getQualifiedLines('cart-u')).map((l) => l.service)).toEqual(['Super Fiber']);
    });

    it('anonymous add-to-cart starts login and stashes the address instead of adding', async () => {
        authState.isAuthenticated = false;
        const user = userEvent.setup();
        const mockAddToCart = vi.fn();

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: 'Sign in to add to cart' }));

        expect(screen.getByRole('status')).toHaveTextContent('Redirecting to sign in…');
        expect(mockAddToCart).not.toHaveBeenCalled();
        expect(mockNavigate).not.toHaveBeenCalled();
        expect(mockLoginWithRedirect).toHaveBeenCalledWith(
            expect.objectContaining({ appState: { returnTo: '/order/qualify' } })
        );
        expect(sessionStorage.getItem('qualifyResumeAddress')).not.toBeNull();
    });

    it('keeps the redirect status region mounted and empty before sign-in starts', () => {
        authState.isAuthenticated = false;
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        const region = screen.getByRole('status');
        expect(region).toBeEmptyDOMElement();
        // role=status already implies aria-live=polite.
        expect(region).not.toHaveAttribute('aria-live');
        expect(region).toHaveAttribute('aria-atomic', 'true');
        expect(region).toHaveClass('qualify-redirect-status');
    });

    it('resets the redirect status and shows an error toast when loginWithRedirect rejects', async () => {
        authState.isAuthenticated = false;
        const err = new Error('popup closed');
        const consoleSpy = vi.spyOn(console, 'error').mockImplementation(() => {});
        mockLoginWithRedirect.mockRejectedValueOnce(err);
        const user = userEvent.setup();

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: 'Sign in to add to cart' }));

        const toast = await screen.findByRole('alert');
        expect(toast).toHaveTextContent('Could not start sign in – try again');
        expect(consoleSpy).toHaveBeenCalledWith('Error starting sign in', err);
        consoleSpy.mockRestore();
        expect(screen.getByRole('status')).toBeEmptyDOMElement();
    });

    it('shows session expired banner when 422 SESSION_EXPIRED error is returned', async () => {
        const user = userEvent.setup();
        const axiosError = {
            isAxiosError: true,
            response: { status: 422, data: { error: 'SESSION_EXPIRED' } },
        };

        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            if (options?.onError) options.onError(axiosError);
        });

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(screen.getByRole('alert')).toHaveTextContent(/session expired/i);
    });

    it('shows not eligible toast when 422 not eligible error is returned', async () => {
        const user = userEvent.setup();
        const axiosError = {
            isAxiosError: true,
            response: { status: 422, data: { error: 'offering not eligible' } },
        };

        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            if (options?.onError) options.onError(axiosError);
        });

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        const toast = await screen.findByRole('alert');
        expect(toast).toHaveTextContent('Not available at your address');
    });

    it('sends a signed-in user without a customer to the profile form, returning to the qualify page', async () => {
        const user = userEvent.setup();
        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            options?.onError?.({
                isAxiosError: true,
                response: { status: 403, data: { error: 'Complete your profile before ordering.', code: 'CUSTOMER_NOT_PROVISIONED' } },
            });
        });
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(), isPending: false, reset: vi.fn(), data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart, isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(mockNavigate).toHaveBeenCalledWith('/complete-profile', { state: { returnTo: '/order/qualify' } });
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('resets a cart that belongs to another account and says so', async () => {
        const user = userEvent.setup();
        localStorage.setItem('cartId', 'stale-cart');
        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            options?.onError?.({
                isAxiosError: true,
                response: { status: 422, data: { error: 'This cart belongs to another customer.', code: 'CART_OF_OTHER_CUSTOMER' } },
            });
        });
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(), isPending: false, reset: vi.fn(), data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart, isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(await screen.findByRole('alert')).toHaveTextContent('That cart belongs to another account');
        expect(localStorage.getItem('cartId')).toBeNull();
        expect(mockNavigate).not.toHaveBeenCalled();
    });

    it('shows generic error toast for non-422 errors', async () => {
        const user = userEvent.setup();
        const genericError = new Error('Network error');

        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            if (options?.onError) options.onError(genericError);
        });

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        const toast = await screen.findByRole('alert');
        expect(toast).toHaveTextContent('Failed to add item – try again');
    });

    it('dismisses session expired banner when dismiss button is clicked', async () => {
        const user = userEvent.setup();
        const axiosError = {
            isAxiosError: true,
            response: { status: 422, data: { error: 'SESSION_EXPIRED' } },
        };

        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            if (options?.onError) options.onError(axiosError);
        });

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(screen.getByRole('alert')).toBeInTheDocument();

        await user.click(screen.getByRole('button', { name: /Dismiss/i }));
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('re-check availability button triggers re-qualification', async () => {
        const user = userEvent.setup();
        const axiosError = {
            isAxiosError: true,
            response: { status: 422, data: { error: 'SESSION_EXPIRED' } },
        };

        const mockAddToCart = vi.fn().mockImplementation((_, options) => {
            if (options?.onError) options.onError(axiosError);
        });
        const mockCheckQualify = vi.fn();
        const mockReset = vi.fn();

        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: mockCheckQualify,
            isPending: false,
            reset: mockReset,
            data: sessionWithOfferings,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: mockAddToCart,
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(screen.getByRole('alert')).toBeInTheDocument();

        await user.click(screen.getByRole('button', { name: /re-check availability/i }));
        expect(mockReset).toHaveBeenCalled();
        expect(mockCheckQualify).toHaveBeenCalled();
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });

    it('on Unqualified: shows reason message and re-check button', () => {
        const mockReset = vi.fn();
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: mockReset,
            data: {
                sessionId: '',
                status: 'Unqualified',
                qualifiedOffers: [],
                unavailabilityReason: 'Outside service area',
            },
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        expect(screen.getByText('Service Not Available')).toBeInTheDocument();
        expect(screen.getByText('Outside service area')).toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Check Another Address/i })).toBeInTheDocument();
    });

    it('on Unqualified: lists the catalog offers as not available with their reasons', () => {
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: {
                sessionId: 's1',
                status: 'Unqualified',
                qualifiedOffers: [
                    {
                        offeringId: 'o1',
                        offeringName: 'Fiber 100',
                        price: { amount: 30, currency: 'EUR', taxIncluded: true },
                        eligibility: 'NOT_AVAILABLE',
                        constraints: ['Address outside service area'],
                    },
                ],
            },
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        expect(screen.getByText('Service Not Available')).toBeInTheDocument();
        expect(screen.getByText('Fiber 100')).toBeInTheDocument();
        expect(screen.getByText('Address outside service area')).toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Add to Cart/i })).toBeDisabled();
    });

    it('on Unqualified: shows the distinct invalid-address message, not the outside-service-area one', () => {
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: vi.fn(),
            data: {
                sessionId: 's1',
                status: 'Unqualified',
                qualifiedOffers: [
                    {
                        offeringId: 'o1',
                        offeringName: 'Fiber 100',
                        price: { amount: 30, currency: 'EUR', taxIncluded: true },
                        eligibility: 'NOT_AVAILABLE',
                        constraints: ['Address not recognised: check street, number, zip and city'],
                    },
                ],
            },
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        expect(screen.getByText('Service Not Available')).toBeInTheDocument();
        expect(screen.getByText('Fiber 100')).toBeInTheDocument();
        expect(screen.getByText('Address not recognised: check street, number, zip and city')).toBeInTheDocument();
        expect(screen.queryByText('Address outside service area')).not.toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Add to Cart/i })).toBeDisabled();
    });

    it('on error: shows error message and retry button', async () => {
        const user = userEvent.setup();
        const mockReset = vi.fn();
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
            reset: mockReset,
            error: new Error('Network error'),
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any
        vi.mocked(api.useAddCartItem).mockReturnValue({
            mutate: vi.fn(),
            isPending: false,
        } as any); // eslint-disable-line @typescript-eslint/no-explicit-any

        render(
            <NotificationProvider>
                <MemoryRouter>
                    <QualifyPage />
                </MemoryRouter>
            </NotificationProvider>
        );

        expect(screen.getByText(/Failed to check qualification/i)).toBeInTheDocument();
        const retryButton = screen.getByRole('button', { name: /Retry/i });
        expect(retryButton).toBeInTheDocument();

        await user.click(retryButton);
        expect(mockReset).toHaveBeenCalled();
    });
});
