import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import PartyDetailPage from './PartyDetailPage'
import * as api from './api'
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'
import { createQueryWrapper } from '../../test/queryWrapper'
import { advancePolling } from '../../test/advancePolling'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm } from '../../test/confirmDialog'

const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))
const getMock = vi.fn()
vi.mock('../../api/client', () => ({ apiClient: { get: (...a: unknown[]) => getMock(...a) } }))
vi.mock('./api', () => ({ useParty: vi.fn(), useDeleteParty: vi.fn() }))

const person = {
    id: 'p1', '@type': 'Individual', givenName: 'John', familyName: 'Doe', status: 'Active',
    relatedParties: [{ id: 'r1', role: 'guardian', relatedPartyId: 'rp-77' }],
}

const renderPage = () => render(
    <MemoryRouter initialEntries={['/parties/p1']}>
        <NotificationProvider>
            <Routes><Route path="/parties/:id" element={<ConfirmProvider><PartyDetailPage /></ConfirmProvider>} /></Routes>
        </NotificationProvider>
    </MemoryRouter>,
    { wrapper: createQueryWrapper().wrapper },
)

beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(api.useDeleteParty).mockReturnValue({ mutate: (_id: string, o: { onSuccess: () => void }) => o.onSuccess(), isPending: false } as never)
})
afterEach(() => vi.useRealTimers())

describe('PartyDetailPage extras', () => {
    it('says "Party not found" when loading finished with neither party nor error', () => {
        vi.mocked(api.useParty).mockReturnValue({ data: undefined, isLoading: false, error: null } as never)
        renderPage()
        expect(screen.getByText(/Party not found/)).toBeInTheDocument()
    })

    it('shows every list section as empty, with a zero count, when the party has none of them', () => {
        const bare = { id: 'p3', '@type': 'Individual', givenName: 'Bare', familyName: 'Party', status: 'Active' }
        vi.mocked(api.useParty).mockReturnValue({ data: bare, isLoading: false, error: null } as never)
        renderPage()
        for (const [title, empty] of [
            ['Contact Mediums', 'No contact mediums'], ['Identifications', 'No identifications'],
            ['Related Parties', 'No related parties'], ['External References', 'No external references'],
            ['Tax Exemptions', 'No tax exemptions'], ['Attachments', 'No attachments'],
        ]) {
            const section = screen.getByRole('region', { name: title })
            expect(section).toHaveTextContent(empty)
            expect(section).toHaveTextContent('0 items')
        }
    })

    it('falls back to the related party id when it has no name', () => {
        vi.mocked(api.useParty).mockReturnValue({ data: person, isLoading: false, error: null } as never)
        renderPage()
        expect(screen.getByText('rp-77')).toBeInTheDocument()
    })

    it('reports an HTTP error from the status check that is not a 404', async () => {
        vi.useFakeTimers()
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        getMock.mockRejectedValue({ response: { status: 500 } })
        vi.mocked(api.useParty).mockReturnValue({ data: person, isLoading: false, error: null } as never)
        renderPage()
        fireEvent.click(screen.getByRole('button', { name: /delete/i }))
        await acceptConfirm()
        await advancePolling(600)
        expect(err).toHaveBeenCalledWith('Error checking status', { response: { status: 500 } })
        expect(mockNavigate).not.toHaveBeenCalled()
        err.mockRestore()
    })
})
