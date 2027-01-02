import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { RecommendationsSection } from './RecommendationsSection'
import * as api from './api'
import * as ordering from '../ordering/api'
import * as storage from '../ordering/storage'
import * as cartId from '../ordering/useCartId'
import * as provisioning from '../provisioning/useProvisioning'
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'

vi.mock('./api', async (orig) => ({ ...(await orig<typeof import('./api')>()), useMyRecommendations: vi.fn() }))
vi.mock('../ordering/api', () => ({ useAddCartItem: vi.fn() }))
vi.mock('../ordering/storage', () => ({ setCartId: vi.fn(), clearCartId: vi.fn() }))
vi.mock('../ordering/useCartId', () => ({ useCartId: vi.fn() }))
vi.mock('../provisioning/useProvisioning', () => ({ useProvisioning: vi.fn() }))
const navigate = vi.fn()
vi.mock('react-router-dom', async () => ({ ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')), useNavigate: () => navigate }))

const upsell = { id: '1', priority: 1, productOffering: { id: 'o1', name: 'Fibre 1000' }, recommendationType: 'up-sell', reasonCode: 'faster', reason: 'Go faster.', recurringPrice: { value: 49.9, unit: 'EUR' } }
const cross = { id: '2', priority: 2, productOffering: { id: 'o2', name: 'Mesh' }, recommendationType: 'cross-sell', reasonCode: 'home', reason: 'Cover the home.' }
const other = { id: '3', priority: 3, productOffering: { id: 'o3', name: 'Extra' }, recommendationType: 'bundle', reasonCode: 'x', reason: 'Something else.' }

const mutate = vi.fn()
const invalidate = vi.fn()

function setup(data: unknown, mutation: { isPending?: boolean; variables?: unknown } = {}) {
    vi.mocked(api.useMyRecommendations).mockReturnValue({ data } as never)
    vi.mocked(ordering.useAddCartItem).mockReturnValue({ mutate, ...mutation } as never)
}

function renderSection(exclude?: string[]) {
    const client = new QueryClient()
    client.invalidateQueries = invalidate
    return render(
        <QueryClientProvider client={client}>
            <MemoryRouter><NotificationProvider><RecommendationsSection excludeOfferingIds={exclude} /></NotificationProvider></MemoryRouter>
        </QueryClientProvider>,
    )
}

beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(cartId.useCartId).mockReturnValue('cart-1')
    vi.mocked(provisioning.useProvisioning).mockReturnValue({ customerId: 'cust-1' } as never)
})

describe('RecommendationsSection', () => {
    it.each([['still loading', undefined], ['nothing to recommend', []]])('renders nothing while %s', (_n, data) => {
        setup(data)
        renderSection()
        expect(screen.queryByRole('heading', { name: 'Recommended for you' })).toBeNull()
    })

    it('shows each offer with its kind, price and reason', () => {
        setup([upsell, cross, other])
        renderSection()
        expect(screen.getByRole('heading', { name: 'Recommended for you' })).toBeInTheDocument()
        const cards = screen.getAllByTestId('recommendation')
        expect(cards).toHaveLength(3)
        expect(cards[0]).toHaveTextContent('Upgrade')
        expect(cards[0]).toHaveTextContent('Fibre 1000')
        expect(cards[0]).toHaveTextContent('€49.90 per month')
        expect(cards[0]).toHaveTextContent('Go faster.')
        expect(cards[1]).toHaveTextContent('Goes well with')
        expect(cards[1]).not.toHaveTextContent('per month')
        expect(cards[2]).toHaveTextContent('Suggested')
    })

    it('leaves out the excluded offerings, and everything when all are excluded', () => {
        setup([upsell, cross])
        const { unmount } = renderSection(['o1'])
        expect(screen.queryByText('Fibre 1000')).toBeNull()
        expect(screen.getByText('Mesh')).toBeInTheDocument()
        unmount()
        renderSection(['o1', 'o2'])
        expect(screen.queryByRole('heading', { name: 'Recommended for you' })).toBeNull()
    })

    it('adds the offer for the customer to the existing cart, then opens the cart', () => {
        setup([upsell])
        renderSection()
        fireEvent.click(screen.getByRole('button', { name: 'Add Fibre 1000 to cart' }))
        expect(mutate).toHaveBeenCalledTimes(1)
        expect(mutate.mock.calls[0][0]).toEqual({ cartId: 'cart-1', customerId: 'cust-1', offeringId: 'o1', quantity: 1 })
        mutate.mock.calls[0][1].onSuccess({ cartId: 'cart-2' })
        expect(storage.setCartId).toHaveBeenCalledWith('cart-2')
        expect(invalidate).toHaveBeenCalledWith({ queryKey: ['cart', 'cart-2'] })
        expect(navigate).toHaveBeenCalledWith('/order/cart')
    })

    it('still opens the cart when the reply names none', () => {
        setup([upsell])
        renderSection()
        fireEvent.click(screen.getByRole('button', { name: 'Add Fibre 1000 to cart' }))
        mutate.mock.calls[0][1].onSuccess(undefined)
        expect(storage.setCartId).not.toHaveBeenCalled()
        expect(navigate).toHaveBeenCalledWith('/order/cart')
    })

    it('forgets another account\'s cart and says so', async () => {
        setup([upsell])
        renderSection()
        fireEvent.click(screen.getByRole('button', { name: 'Add Fibre 1000 to cart' }))
        mutate.mock.calls[0][1].onError(Object.assign(new Error('x'), { isAxiosError: true, response: { status: 422, data: { code: 'CART_OF_OTHER_CUSTOMER' } } }))
        expect(storage.clearCartId).toHaveBeenCalled()
        expect(await screen.findByText(/belongs to another account/)).toBeInTheDocument()
        expect(navigate).not.toHaveBeenCalled()
    })

    it.each([
        ['another 422', Object.assign(new Error('x'), { isAxiosError: true, response: { status: 422, data: { code: 'OTHER' } } })],
        ['another status', Object.assign(new Error('x'), { isAxiosError: true, response: { status: 500, data: {} } })],
        ['a network failure', new Error('Network Error')],
    ])('tells the customer when the add fails (%s)', async (_n, err) => {
        setup([upsell])
        renderSection()
        fireEvent.click(screen.getByRole('button', { name: 'Add Fibre 1000 to cart' }))
        mutate.mock.calls[0][1].onError(err)
        expect(await screen.findByText('Failed to add item – try again')).toBeInTheDocument()
        expect(storage.clearCartId).not.toHaveBeenCalled()
    })

    it('disables every add while one is pending and marks only that one busy', () => {
        setup([upsell, cross], { isPending: true, variables: { offeringId: 'o2' } })
        renderSection()
        const a = screen.getByRole('button', { name: 'Add Fibre 1000 to cart' })
        const b = screen.getByRole('button', { name: 'Add Mesh to cart' })
        expect(a).toBeDisabled()
        expect(b).toBeDisabled()
        expect(a).not.toHaveAttribute('aria-busy')
        expect(b).toHaveAttribute('aria-busy', 'true')
    })

    it('an add from a customer without a cart yet starts a new one', () => {
        vi.mocked(cartId.useCartId).mockReturnValue(undefined)
        setup([cross])
        renderSection()
        fireEvent.click(screen.getByRole('button', { name: 'Add Mesh to cart' }))
        expect(mutate.mock.calls[0][0]).toEqual({ cartId: undefined, customerId: 'cust-1', offeringId: 'o2', quantity: 1 })
    })
})
