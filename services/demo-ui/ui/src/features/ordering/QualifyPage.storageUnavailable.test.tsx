import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { render, screen } from '@testing-library/react'
import userEvent from '@testing-library/user-event'
import { MemoryRouter } from 'react-router-dom'
import { breakSessionStorage } from '../../test/brokenSessionStorage'

vi.mock('./api', () => ({ useCheckQualification: vi.fn(), useAddCartItem: vi.fn() }))
vi.mock('../provisioning/useProvisioning', () => ({ useProvisioning: () => ({ customerId: 'cust-1' }) }))
const auth = vi.hoisted(() => ({ isAuthenticated: true, login: vi.fn() }))
vi.mock('../../auth/context', () => ({
    useAuth: () => ({ isAuthenticated: auth.isAuthenticated, loginWithRedirect: auth.login }),
}))
vi.mock('../../design-system/components/common/Toast', () => ({ useNotification: () => ({ showToast: vi.fn() }) }))

let restore: () => void
let api: typeof import('./api')
let QualifyPage: typeof import('./QualifyPage').default
const checkQualify = vi.fn()

// QualifyPage keeps a module-level in-memory resume copy; load a fresh module per test so tests are order-independent
beforeEach(async () => {
    vi.resetModules()
    vi.clearAllMocks()
    auth.isAuthenticated = true
    auth.login.mockResolvedValue(undefined)
    restore = breakSessionStorage()
    api = await import('./api')
    QualifyPage = (await import('./QualifyPage')).default
    vi.mocked(api.useCheckQualification).mockReturnValue({ mutate: checkQualify, isPending: false, data: undefined, error: null, reset: vi.fn() } as never)
    vi.mocked(api.useAddCartItem).mockReturnValue({ mutate: vi.fn(), isPending: false } as never)
})
afterEach(() => {
    restore()
    vi.restoreAllMocks()
})

describe('QualifyPage with unusable sessionStorage', () => {
    it('renders an empty form and simply has no resume', () => {
        render(<MemoryRouter><QualifyPage /></MemoryRouter>)
        expect(screen.getByLabelText('Street')).toHaveValue('')
        expect(checkQualify).not.toHaveBeenCalled()
    })

    it('anonymous add-to-cart still starts login without throwing', async () => {
        auth.isAuthenticated = false
        vi.mocked(api.useCheckQualification).mockReturnValue({
            mutate: checkQualify,
            isPending: false,
            reset: vi.fn(),
            error: null,
            data: {
                sessionId: 's1',
                status: 'Qualified',
                qualifiedOffers: [{ offeringId: 'o1', offeringName: 'Fiber', price: { amount: 1, currency: 'EUR', taxIncluded: true }, eligibility: 'QUALIFIED' }],
            },
        } as never)
        render(<MemoryRouter><QualifyPage /></MemoryRouter>)
        await userEvent.setup().click(screen.getByRole('button', { name: 'Sign in to add to cart' }))
        expect(auth.login).toHaveBeenCalledTimes(1)
    })
})
