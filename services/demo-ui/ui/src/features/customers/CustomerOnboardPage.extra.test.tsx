import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import CustomerOnboardPage from './CustomerOnboardPage'
import * as api from './api'

vi.mock('./api')
const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))
vi.mock('../parties/components/PartyPicker', () => ({
    default: ({ onChange }: { onChange: (p: unknown) => void }) => (
        <div>
            <button type="button" onClick={() => onChange({ id: 'p1', '@type': 'Individual', givenName: 'John', familyName: 'Doe' })}>pick-john</button>
            <button type="button" onClick={() => onChange({ id: 'p2', '@type': 'Organization', tradingName: 'Acme' })}>pick-acme</button>
            <button type="button" onClick={() => onChange(null)}>pick-none</button>
        </div>
    ),
}))

const mutateAsync = vi.fn()
const renderPage = () => render(<MemoryRouter><CustomerOnboardPage /></MemoryRouter>)

beforeEach(() => {
    vi.resetAllMocks()
    vi.mocked(api.useOnboardCustomer).mockReturnValue({ mutateAsync, isPending: false } as never)
})
afterEach(() => vi.restoreAllMocks())

describe('CustomerOnboardPage extras', () => {
    it('refuses to submit without a party and name', () => {
        const alertSpy = vi.spyOn(window, 'alert').mockImplementation(() => {})
        const { container } = renderPage()
        fireEvent.submit(container.querySelector('form')!)
        expect(alertSpy).toHaveBeenCalledWith('Please select a party and enter a customer name')
        expect(mutateAsync).not.toHaveBeenCalled()
    })

    it('keeps an already typed name when a party is picked, and tolerates clearing the party', () => {
        renderPage()
        fireEvent.change(screen.getByLabelText('Customer Name'), { target: { value: 'Typed' } })
        fireEvent.click(screen.getByText('pick-acme'))
        expect(screen.getByLabelText('Customer Name')).toHaveValue('Typed')
        fireEvent.click(screen.getByText('pick-none'))
        expect(screen.getByRole('button', { name: /Onboard Customer/ })).toBeDisabled()
    })

    it('manages consents: add, edit type, remove', () => {
        renderPage()
        expect(screen.getByText('No privacy consents added')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Add Consent' }))
        fireEvent.change(screen.getByPlaceholderText('Consent Type'), { target: { value: 'Marketing' } })
        expect(screen.getByPlaceholderText('Consent Type')).toHaveValue('Marketing')
        fireEvent.click(screen.getByRole('button', { name: '×' }))
        expect(screen.getByText('No privacy consents added')).toBeInTheDocument()
    })

    it('toggles the credit profile off again and treats non-numeric scores as 0', () => {
        renderPage()
        fireEvent.click(screen.getByLabelText('Add Credit Profile'))
        fireEvent.change(screen.getByLabelText('Credit Score'), { target: { value: '700' } })
        expect(screen.getByLabelText('Credit Score')).toHaveValue(700)
        fireEvent.change(screen.getByLabelText('Credit Score'), { target: { value: '' } })
        fireEvent.change(screen.getByLabelText('Risk Score'), { target: { value: '5' } })
        fireEvent.change(screen.getByLabelText('Risk Score'), { target: { value: '' } })
        expect(screen.getByLabelText('Risk Score')).toHaveValue(null)
        fireEvent.click(screen.getByLabelText('Add Credit Profile'))
        expect(screen.queryByLabelText('Credit Score')).not.toBeInTheDocument()
    })

    it('edits every account field and removes the account', () => {
        renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Add Account' }))
        fireEvent.change(screen.getByPlaceholderText('Account Name'), { target: { value: 'N' } })
        fireEvent.change(screen.getByPlaceholderText('Type'), { target: { value: 'T' } })
        fireEvent.change(screen.getByPlaceholderText('Bill Format'), { target: { value: 'XML' } })
        fireEvent.change(screen.getByPlaceholderText('Cycle'), { target: { value: 'Weekly' } })
        expect(screen.getByPlaceholderText('Bill Format')).toHaveValue('XML')
        expect(screen.getByPlaceholderText('Cycle')).toHaveValue('Weekly')
        fireEvent.click(screen.getByRole('button', { name: '×' }))
        expect(screen.getByText('No accounts added')).toBeInTheDocument()
    })

    it('submits a credit profile and stays on the page when onboarding fails', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        mutateAsync.mockRejectedValue(new Error('x'))
        renderPage()
        fireEvent.click(screen.getByText('pick-john'))
        fireEvent.click(screen.getByLabelText('Add Credit Profile'))
        fireEvent.change(screen.getByLabelText('Credit Score'), { target: { value: '700' } })
        fireEvent.submit(document.getElementById('onboard-form')!)
        await waitFor(() => expect(err).toHaveBeenCalled())
        expect(mutateAsync).toHaveBeenCalledWith(expect.objectContaining({
            name: 'John Doe', partyId: 'p1',
            creditProfiles: [expect.objectContaining({ creditScore: 700, creditRiskScore: 0 })],
        }))
        expect(mockNavigate).not.toHaveBeenCalled()
    })

    it('submits without a credit profile as an empty list and returns to the customer list', async () => {
        mutateAsync.mockResolvedValue({})
        renderPage()
        fireEvent.click(screen.getByText('pick-acme'))
        fireEvent.submit(document.getElementById('onboard-form')!)
        await waitFor(() => expect(mockNavigate).toHaveBeenCalledWith('/customers'))
        expect(mutateAsync).toHaveBeenCalledWith(expect.objectContaining({ name: 'Acme', partyId: 'p2', creditProfiles: [] }))
    })

    it('shows a spinner-state button while pending', () => {
        vi.mocked(api.useOnboardCustomer).mockReturnValue({ mutateAsync, isPending: true } as never)
        renderPage()
        expect(screen.getByRole('button', { name: /Onboard Customer/ })).toBeDisabled()
    })
})
