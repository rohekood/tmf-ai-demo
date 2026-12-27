import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, screen, fireEvent } from '@testing-library/react'
import { MemoryRouter } from 'react-router-dom'
import QualifyPage from './QualifyPage'
import * as api from './api'
import { QUALIFY_RESUME_KEY } from './storage'

vi.mock('./api', () => ({ useCheckQualification: vi.fn(), useAddCartItem: vi.fn() }))
vi.mock('../provisioning/useProvisioning', () => ({ useProvisioning: () => ({ customerId: 'cust-1' }) }))
const auth = vi.hoisted(() => ({ isAuthenticated: true }))
vi.mock('../../auth/context', () => ({
    useAuth: () => ({ isAuthenticated: auth.isAuthenticated, loginWithRedirect: vi.fn() }),
}))
vi.mock('../../design-system/components/common/Toast', () => ({ useNotification: () => ({ showToast: vi.fn() }) }))
const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))

const checkQualify = vi.fn()
const addToCart = vi.fn()
function setup(result?: unknown, error: unknown = null) {
    vi.mocked(api.useCheckQualification).mockReturnValue({ mutate: checkQualify, isPending: false, data: result, error, reset: vi.fn() } as never)
    vi.mocked(api.useAddCartItem).mockReturnValue({ mutate: addToCart, isPending: false } as never)
}
const renderPage = () => render(<MemoryRouter><QualifyPage /></MemoryRouter>)

const address = { street: 'Main', number: '1', city: 'Tallinn', zip: '10111' }

beforeEach(() => { vi.clearAllMocks(); localStorage.clear(); sessionStorage.clear(); auth.isAuthenticated = true; setup() })

describe('QualifyPage resume after login', () => {
    it('prefills the form from the stashed address and re-runs qualification once authenticated', () => {
        sessionStorage.setItem(QUALIFY_RESUME_KEY, JSON.stringify(address))
        renderPage()
        expect(screen.getByLabelText('Street')).toHaveValue('Main')
        expect(checkQualify).toHaveBeenCalledWith({ address })
        expect(sessionStorage.getItem(QUALIFY_RESUME_KEY)).toBeNull()
    })

    it('does not re-run qualification while anonymous', () => {
        auth.isAuthenticated = false
        sessionStorage.setItem(QUALIFY_RESUME_KEY, JSON.stringify(address))
        renderPage()
        expect(checkQualify).not.toHaveBeenCalled()
        expect(sessionStorage.getItem(QUALIFY_RESUME_KEY)).not.toBeNull()
    })

    it('ignores malformed resume state', () => {
        sessionStorage.setItem(QUALIFY_RESUME_KEY, '{not json')
        renderPage()
        expect(screen.getByLabelText('Street')).toHaveValue('')
        expect(checkQualify).not.toHaveBeenCalled()
        expect(sessionStorage.getItem(QUALIFY_RESUME_KEY)).toBeNull()
    })

    it('does nothing when there is no stashed address', () => {
        renderPage()
        expect(checkQualify).not.toHaveBeenCalled()
    })
})

describe('QualifyPage results', () => {
    it('shows the fallback reason when the service is unavailable without a reason', () => {
        setup({ sessionId: 's', status: 'Unqualified', qualifiedOffers: [] })
        renderPage()
        expect(screen.getByText('The service is not available at the provided address.')).toBeInTheDocument()
    })

    it('shows the given reason for an unavailable address', () => {
        setup({ sessionId: 's', status: 'Unqualified', qualifiedOffers: [], unavailabilityReason: 'No fibre here' })
        renderPage()
        expect(screen.getByText('No fibre here')).toBeInTheDocument()
    })

    it('says so when a qualified address has no offerings', () => {
        setup({ sessionId: 's', status: 'Qualified', qualifiedOffers: [] })
        renderPage()
        expect(screen.getByText(/No offerings available for this address\. Try another address/)).toBeInTheDocument()
    })

    it('does not store a cart id when the response has none, but still goes to the cart', () => {
        setup({
            sessionId: 's', status: 'Qualified',
            qualifiedOffers: [{ offeringId: 'o1', offeringName: 'Fibre', price: { amount: 1, currency: 'EUR', taxIncluded: false }, eligibility: 'QUALIFIED' }],
        })
        addToCart.mockImplementation((_req, cbs) => cbs.onSuccess(undefined))
        renderPage()
        fireEvent.click(screen.getByRole('button', { name: /Add to Cart/i }))
        expect(localStorage.getItem('cartId')).toBeNull()
        expect(mockNavigate).toHaveBeenCalledWith('/order/cart')
    })

    it('ignores add-to-cart when the result carries no session id', () => {
        setup({
            status: 'Qualified',
            qualifiedOffers: [{ offeringId: 'o1', offeringName: 'Fibre', price: { amount: 1, currency: 'EUR', taxIncluded: false }, eligibility: 'QUALIFIED' }],
        })
        renderPage()
        fireEvent.click(screen.getByRole('button', { name: /Add to Cart/i }))
        expect(addToCart).not.toHaveBeenCalled()
    })

    it('shows the loader while adding to the cart', () => {
        setup()
        vi.mocked(api.useAddCartItem).mockReturnValue({ mutate: addToCart, isPending: true } as never)
        renderPage()
        expect(screen.getByText('Loading...')).toBeInTheDocument()
    })
})
