import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { render, screen, fireEvent, act } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import CartPage from './CartPage'
import CheckoutPage from './CheckoutPage'
import { OfferingCard } from './OfferingCard'
import OrderStatusPage from './OrderStatusPage'
import OrderStepTracker from './OrderStepTracker'
import * as api from './api'
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'

vi.mock('../catalog/api', () => ({ useOfferings: () => ({ data: undefined }) }))
vi.mock('../recommendations/RecommendationsSection', () => ({ RecommendationsSection: () => null }))
vi.mock('./api', () => ({
    useCart: vi.fn(), useRemoveCartItem: vi.fn(), useCheckout: vi.fn(), useSagaStatus: vi.fn(), usePaymentConfig: vi.fn(),
}))
const prov = vi.hoisted(() => ({ customerId: 'cust-1' as string | undefined }))
vi.mock('../provisioning/useProvisioning', () => ({ useProvisioning: () => prov }))
const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))

beforeEach(() => { vi.clearAllMocks(); localStorage.clear(); prov.customerId = 'cust-1' })
afterEach(() => vi.restoreAllMocks())

const wrap = (ui: React.ReactElement) => render(
    <QueryClientProvider client={new QueryClient()}><MemoryRouter>{ui}</MemoryRouter></QueryClientProvider>,
)

describe('CartPage', () => {
    it('falls back to the offering id when an item has no name, and removes with the stored cart id', () => {
        localStorage.setItem('cartId', 'cart-9')
        const mutate = vi.fn()
        vi.mocked(api.useRemoveCartItem).mockReturnValue({ mutate, isPending: false } as never)
        vi.mocked(api.useCart).mockReturnValue({
            data: { items: [{ id: 'i1', offeringId: 'off-7', quantity: 1, price: 5, currency: 'EUR' }], totalPrice: 5, currency: 'EUR' },
            isLoading: false, error: null,
        } as never)
        wrap(<NotificationProvider><CartPage /></NotificationProvider>)
        expect(screen.getByText('Offering: off-7')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Remove' }))
        expect(mutate).toHaveBeenCalledWith({ cartId: 'cart-9', itemId: 'i1' }, expect.any(Object))
        mutate.mock.calls[0][1].onSuccess()
    })

    it('shows an error and treats a missing cart as empty', () => {
        vi.mocked(api.useRemoveCartItem).mockReturnValue({ mutate: vi.fn(), isPending: false } as never)
        vi.mocked(api.useCart).mockReturnValue({ data: undefined, isLoading: false, error: new Error('x') } as never)
        const { unmount } = wrap(<NotificationProvider><CartPage /></NotificationProvider>)
        expect(screen.getByText('Could not load cart. Please try again.')).toBeInTheDocument()
        unmount()
        vi.mocked(api.useCart).mockReturnValue({ data: undefined, isLoading: false, error: null } as never)
        wrap(<NotificationProvider><CartPage /></NotificationProvider>)
        expect(api.useCart).toHaveBeenLastCalledWith(undefined)
        expect(screen.getByText('Your cart is empty.')).toBeInTheDocument()
    })
})

describe('CheckoutPage', () => {
    const cart = { items: [{ id: 'i', offeringId: 'o', quantity: 1 }] }
    const setup = (mutate = vi.fn(), isPending = false, isLoading = false) => {
        localStorage.setItem('cartId', 'cart-1')
        vi.mocked(api.useCheckout).mockReturnValue({ mutate, isPending } as never)
        vi.mocked(api.useCart).mockReturnValue({ data: cart, isLoading } as never)
        vi.mocked(api.usePaymentConfig).mockReturnValue({ data: { provider: 'mock', publishableKey: '', mock: true }, isLoading: false, isError: false, refetch: vi.fn() } as never)
    }
    // The customer gives a test card to the (mock) hosted capture: the page then holds its token.
    const giveCard = () => fireEvent.click(screen.getByRole('button', { name: 'Use this card' }))

    it('shows only a loader while the cart loads', () => {
        setup(vi.fn(), false, true)
        wrap(<NotificationProvider><CheckoutPage /></NotificationProvider>)
        expect(screen.getByText('Loading...')).toBeInTheDocument()
        expect(screen.queryByText('Checkout')).not.toBeInTheDocument()
    })

    it('does not submit without a customer id', () => {
        const mutate = vi.fn()
        const alertSpy = vi.spyOn(window, 'alert').mockImplementation(() => {})
        prov.customerId = undefined
        setup(mutate)
        wrap(<NotificationProvider><CheckoutPage /></NotificationProvider>)
        giveCard()
        fireEvent.click(screen.getByRole('button', { name: /Place Order/ }))
        expect(screen.getByRole('alert')).toHaveTextContent('not ready')
        expect(alertSpy).not.toHaveBeenCalled()
        expect(mutate).not.toHaveBeenCalled()
    })

    it('submits the captured payment method token, then navigates to the saga status', () => {
        const mutate = vi.fn()
        setup(mutate)
        wrap(<NotificationProvider><CheckoutPage /></NotificationProvider>)
        fireEvent.click(screen.getByRole('radio', { name: /Mastercard/ }))
        giveCard()
        fireEvent.click(screen.getByRole('button', { name: /Place Order/ }))
        expect(mutate).toHaveBeenCalledWith(
            { cartId: 'cart-1', customerId: 'cust-1', paymentDetails: { method: 'card', token: expect.stringMatching(/^tok_mock_mc_5555_[0-9a-f]{8}$/) } },
            expect.any(Object),
        )
        mutate.mock.calls[0][1].onSuccess({ sagaId: 'sg-1' })
        expect(mockNavigate).toHaveBeenCalledWith('/order/status/sg-1')
    })

    it('toasts (not alerts) on checkout failure', () => {
        const mutate = vi.fn()
        const alertSpy = vi.spyOn(window, 'alert').mockImplementation(() => {})
        setup(mutate)
        wrap(<NotificationProvider><CheckoutPage /></NotificationProvider>)
        giveCard()
        fireEvent.click(screen.getByRole('button', { name: /Place Order/ }))
        act(() => mutate.mock.calls[0][1].onError(new Error('declined')))
        expect(screen.getByRole('alert')).toHaveTextContent('Could not complete checkout. Please try again.')
        expect(screen.getByRole('alert')).not.toHaveTextContent('declined')
        expect(alertSpy).not.toHaveBeenCalled()
    })

    it('shows the server reason, or friendly text for a 403, on checkout failure', () => {
        const mutate = vi.fn()
        setup(mutate)
        wrap(<NotificationProvider><CheckoutPage /></NotificationProvider>)
        giveCard()
        fireEvent.click(screen.getByRole('button', { name: /Place Order/ }))
        act(() => mutate.mock.calls[0][1].onError({ response: { status: 403 }, message: 'Request failed with status code 403' }))
        expect(screen.getByRole('alert')).toHaveTextContent('You are not allowed to complete checkout.')
    })

    it('shows the server-supplied reason on checkout failure', () => {
        const mutate = vi.fn()
        setup(mutate)
        wrap(<NotificationProvider><CheckoutPage /></NotificationProvider>)
        giveCard()
        fireEvent.click(screen.getByRole('button', { name: /Place Order/ }))
        act(() => mutate.mock.calls[0][1].onError({ response: { status: 402, data: { error: 'Card declined by issuer' } } }))
        expect(screen.getByRole('alert')).toHaveTextContent('Card declined by issuer')
    })

    it('shows processing state while pending', () => {
        setup(vi.fn(), true)
        wrap(<NotificationProvider><CheckoutPage /></NotificationProvider>)
        expect(screen.getByRole('button', { name: /Processing/ })).toBeDisabled()
        expect(screen.getByText('Loading...')).toBeInTheDocument()
    })
})

describe('OfferingCard price note', () => {
    const base = { offeringId: 'o', offeringName: 'Fibre', price: { amount: 1, currency: 'EUR', taxIncluded: false }, eligibility: 'QUALIFIED' as const }

    it('tells anonymous users the generic price is a standard price', () => {
        render(<OfferingCard offering={{ ...base, priceType: 'generic' }} onAddToCart={vi.fn()} isAddingToCart={false} isAuthenticated={false} />)
        expect(screen.getByText('Standard price — sign in for your pricing')).toBeInTheDocument()
    })

    it('tells signed-in users their tier pricing is applied in the cart', () => {
        render(<OfferingCard offering={{ ...base, priceType: 'generic' }} onAddToCart={vi.fn()} isAddingToCart={false} isAuthenticated />)
        expect(screen.getByText('Standard price — your tier pricing is applied in the cart')).toBeInTheDocument()
    })

    it('shows no note without a price type', () => {
        render(<OfferingCard offering={base} onAddToCart={vi.fn()} isAddingToCart={false} isAuthenticated />)
        expect(screen.queryByText(/Standard price/)).not.toBeInTheDocument()
    })
})

describe('OrderStatusPage while refetching with data', () => {
    it('shows an error message when the status cannot be fetched', () => {
        vi.mocked(api.useSagaStatus).mockReturnValue({ data: undefined, isLoading: false, error: new Error('x') } as never)
        render(<MemoryRouter initialEntries={['/order/status/s1']}><OrderStatusPage /></MemoryRouter>)
        expect(screen.getByText('Could not load order status. Please try again.')).toBeInTheDocument()
    })

    it('shows only the loader on first load without data', () => {
        vi.mocked(api.useSagaStatus).mockReturnValue({ data: undefined, isLoading: true, error: null } as never)
        render(<MemoryRouter initialEntries={['/order/status/s1']}><OrderStatusPage /></MemoryRouter>)
        expect(screen.getByText('Loading order status...')).toBeInTheDocument()
        expect(screen.queryByText('Processing Order')).not.toBeInTheDocument()
    })

    it('does not show the full-page loader once data exists', () => {
        vi.mocked(api.useSagaStatus).mockReturnValue({ data: { status: 'IN_PROGRESS', currentStep: 'INVENTORY' }, isLoading: true, error: null } as never)
        render(<MemoryRouter initialEntries={['/order/status/s1']}><OrderStatusPage /></MemoryRouter>)
        expect(screen.getByText('Processing Order')).toBeInTheDocument()
    })
})

describe('OrderStepTracker', () => {
    it('marks the order step by saga progress', () => {
        const { rerender } = render(<OrderStepTracker sagaStatus="IN_PROGRESS" currentStep="ORDER_CREATION" />)
        expect(screen.getByTestId('step-order')).toHaveAttribute('data-status', 'current')
        rerender(<OrderStepTracker sagaStatus="COMPLETED" currentStep="ORDER_CREATION" />)
        expect(screen.getByTestId('step-order')).toHaveAttribute('data-status', 'completed')
        rerender(<OrderStepTracker sagaStatus="FAILED" currentStep="ORDER_CREATION" />)
        expect(screen.getByTestId('step-order')).toHaveAttribute('data-status', 'failed')
        rerender(<OrderStepTracker sagaStatus="IN_PROGRESS" currentStep="INVENTORY" />)
        expect(screen.getByTestId('step-order')).toHaveAttribute('data-status', 'pending')
    })
})
