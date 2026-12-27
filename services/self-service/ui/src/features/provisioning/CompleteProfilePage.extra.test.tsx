import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import CompleteProfilePage from './CompleteProfilePage'

const showToast = vi.fn()
const mutate = vi.fn()
const auth = vi.hoisted(() => ({ user: undefined as undefined | { name?: string; email?: string } }))
let pending = false
vi.mock('../../auth/context', () => ({ useAuth: () => ({ user: auth.user }) }))
vi.mock('../../design-system/components/common/Toast', () => ({ useNotification: () => ({ showToast }) }))
vi.mock('./api', () => ({
    meCustomerQueryKey: ['me', 'customer'],
    useProvisionCustomer: () => ({ mutate, isPending: pending }),
}))
const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))

const renderPage = (state?: unknown) => {
    const qc = new QueryClient()
    render(
        <QueryClientProvider client={qc}>
            <MemoryRouter initialEntries={[{ pathname: '/complete-profile', state }]}><CompleteProfilePage /></MemoryRouter>
        </QueryClientProvider>,
    )
    return qc
}

beforeEach(() => { vi.clearAllMocks(); pending = false; auth.user = { name: 'Ann Marie Lee', email: 'a@x.io' } })

describe('CompleteProfilePage', () => {
    it('prefills names by splitting the display name and shows the email read-only', () => {
        renderPage()
        expect(screen.getByLabelText('First name')).toHaveValue('Ann')
        expect(screen.getByLabelText('Last name')).toHaveValue('Marie Lee')
        expect(screen.getByLabelText('Email')).toBeDisabled()
        expect(screen.getByLabelText('Email')).toHaveValue('a@x.io')
    })

    it('handles a single-word name and a missing user', () => {
        auth.user = { name: 'Cher' }
        renderPage()
        expect(screen.getByLabelText('First name')).toHaveValue('Cher')
        expect(screen.getByLabelText('Last name')).toHaveValue('')
        expect(screen.getByLabelText('Email')).toHaveValue('')
    })

    it('leaves names empty when the user has no name', () => {
        auth.user = undefined
        renderPage()
        expect(screen.getByLabelText('First name')).toHaveValue('')
    })

    it('submits every edited field (without the email) and resumes at returnTo', async () => {
        mutate.mockImplementation((_form, cbs) => cbs.onSuccess({ status: 'ready' }))
        const qc = renderPage({ returnTo: '/order/cart' })
        const set = (label: string, v: string) => fireEvent.change(screen.getByLabelText(label), { target: { value: v } })
        set('First name', 'A'); set('Last name', 'B'); set('Phone', '1'); set('Street', 's')
        set('City', 'c'); set('Postcode', 'pc'); set('Country', 'EE')
        fireEvent.click(screen.getByRole('button', { name: 'Save and continue' }))
        expect(mutate).toHaveBeenCalledWith(
            { givenName: 'A', familyName: 'B', phone: '1', street: 's', city: 'c', postcode: 'pc', country: 'EE' },
            expect.any(Object),
        )
        expect(qc.getQueryData(['me', 'customer'])).toEqual({ status: 'ready' })
        expect(showToast).toHaveBeenCalledWith('Profile saved', 'success')
        expect(mockNavigate).toHaveBeenCalledWith('/order/cart', { replace: true })
    })

    it('defaults returnTo to / and reports failures', async () => {
        mutate.mockImplementation((_form, cbs) => cbs.onError())
        renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Save and continue' }))
        await waitFor(() => expect(showToast).toHaveBeenCalledWith('Failed to save profile – try again', 'error'))
        expect(mockNavigate).not.toHaveBeenCalled()
    })

    const httpError = (status: number, data: unknown) => ({ response: { status, data } })
    it.each([
        ['502 (upstream failed)', httpError(502, { error: 'internal error', correlationId: 'c1' }),
            'The profile service is temporarily unavailable – please try again in a moment.'],
        ['502 without a body', httpError(502, '<html>Bad Gateway</html>'),
            'The profile service is temporarily unavailable – please try again in a moment.'],
        ['409 with the server reason', httpError(409, { error: 'a party with these details already exists' }),
            'a party with these details already exists'],
        ['409 without a reason', httpError(409, {}), 'A profile with these details already exists.'],
        ['404 (party or customer gone)', httpError(404, { error: 'party not found' }),
            'We could not find your account record – please reload the page and try again.'],
        ['422 with the server reason', httpError(422, { error: 'invalid payload' }), 'invalid payload'],
        ['500 with no reason', httpError(500, {}), 'Failed to save profile – try again'],
        ['a network error', new Error('Network Error'), 'Failed to save profile – try again'],
    ])('explains a failed save: %s', async (_name, err, message) => {
        mutate.mockImplementation((_form, cbs) => cbs.onError(err))
        renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Save and continue' }))
        await waitFor(() => expect(showToast).toHaveBeenCalledWith(message, 'error'))
        expect(mockNavigate).not.toHaveBeenCalled()
    })

    it('disables the button while saving', () => {
        pending = true
        renderPage()
        expect(screen.getByRole('button', { name: 'Saving...' })).toBeDisabled()
    })
})

describe('CompleteProfilePage with non-string Auth0 claims', () => {
    it('renders empty name and email fields instead of throwing', () => {
        auth.user = { name: 12345, email: { a: 1 } } as unknown as { name?: string; email?: string }
        renderPage()
        expect((screen.getByLabelText(/First name/i) as HTMLInputElement).value).toBe('')
        expect((screen.getByLabelText(/Email/i) as HTMLInputElement).value).toBe('')
    })
})
