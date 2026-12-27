import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import CustomerDetailPage from './CustomerDetailPage'
import * as api from './api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, cancelConfirm } from '../../test/confirmDialog'

vi.mock('./api')
vi.mock('./components/LogInteractionModal', () => ({
    default: ({ customerId, onClose }: { customerId: string; onClose: () => void }) => (
        <div data-testid="modal">modal for {customerId}<button onClick={onClose}>close-modal</button></div>
    ),
}))
const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))

const mutate = vi.fn()
const base = { id: 'c1', name: 'Acme', status: 'active', partyId: 'abcdefghijkl' }

function renderWith(customer: unknown, error: unknown = null) {
    vi.mocked(api.useCustomer).mockReturnValue({ data: customer, isLoading: false, error } as never)
    return render(
        <MemoryRouter initialEntries={['/customers/c1']}>
            <Routes><Route path="/customers/:id" element={<ConfirmProvider><CustomerDetailPage /></ConfirmProvider>} /></Routes>
        </MemoryRouter>,
    )
}

beforeEach(() => {
    vi.resetAllMocks()
    vi.mocked(api.useDeleteCustomer).mockReturnValue({ mutate, isPending: false } as never)
})

describe('CustomerDetailPage actions and empty states', () => {
    it('shows the loader error message and a not-found fallback', () => {
        const { unmount } = renderWith(undefined, new Error('boom'))
        expect(screen.getByRole('alert')).toHaveTextContent('Could not load customer. Please try again.')
        unmount()
        renderWith(undefined, null)
        expect(screen.getByRole('status')).toHaveTextContent('Customer not found')
    })

    it('uses a short party id when there is no party name, and shows empty sections', () => {
        renderWith(base)
        expect(screen.getByText(/Party: abcdefgh/)).toBeInTheDocument()
        expect(screen.getByText('No credit profile')).toBeInTheDocument()
        expect(screen.getByText('No customer accounts')).toBeInTheDocument()
        expect(screen.getByText('No privacy consents')).toBeInTheDocument()
    })

    it('lists privacy consents with status', () => {
        renderWith({ ...base, privacyConsents: [{ id: 'k1', consentType: 'Marketing', status: 'granted' }] })
        expect(screen.getByText('Marketing')).toBeInTheDocument()
        expect(screen.getByText('granted')).toHaveClass('consent-status--granted')
    })

    it('opens and closes the log-interaction modal', () => {
        renderWith(base)
        expect(screen.queryByTestId('modal')).not.toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: /Log Interaction/ }))
        expect(screen.getByTestId('modal')).toHaveTextContent('modal for c1')
        fireEvent.click(screen.getByText('close-modal'))
        expect(screen.queryByTestId('modal')).not.toBeInTheDocument()
    })

    it('keeps Log Interaction in the page header actions, next to Edit and Delete, not in a section', () => {
        const { container } = renderWith(base)
        const actions = container.querySelector('.page-header .page-actions') as HTMLElement
        const logButtons = screen.getAllByRole('button', { name: /Log Interaction/ })
        expect(logButtons).toHaveLength(1)
        expect(actions).toContainElement(logButtons[0])
        expect(actions).toContainElement(screen.getByRole('link', { name: /Edit/ }))
        expect(screen.getByRole('region', { name: 'Interactions' })).not.toContainElement(logButtons[0])
    })

    it('deletes after confirmation and navigates to the list on success', async () => {
        renderWith(base)
        fireEvent.click(screen.getByRole('button', { name: /Delete/ }))
        await cancelConfirm()
        expect(mutate).not.toHaveBeenCalled()
        fireEvent.click(screen.getByRole('button', { name: /Delete/ }))
        await acceptConfirm()
        expect(mutate).toHaveBeenCalledWith('c1', expect.objectContaining({ onSuccess: expect.any(Function) }))
        mutate.mock.calls[0][1].onSuccess()
        expect(mockNavigate).toHaveBeenCalledWith('/customers')
    })
})
