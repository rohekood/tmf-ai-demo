import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import CustomerListPage from './CustomerListPage'
import * as api from './api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, cancelConfirm, findConfirmDialog } from '../../test/confirmDialog'

vi.mock('./api')
const mutate = vi.fn()

const customers = [
    { id: '1', name: 'Zed Corp', status: 'active', partyId: 'abcdefghijkl' },
    { id: '2', name: 'Alpha Ltd', status: 'prospecting', partyId: 'p2', partyName: 'Alpha Party' },
]

function renderPage(entry = '/customers') {
    return render(<MemoryRouter initialEntries={[entry]}><ConfirmProvider><CustomerListPage /></ConfirmProvider></MemoryRouter>)
}

beforeEach(() => {
    vi.resetAllMocks()
    vi.mocked(api.useCustomers).mockReturnValue({ data: customers, isLoading: false, error: null } as never)
    vi.mocked(api.useDeleteCustomer).mockReturnValue({ mutate, isPending: false } as never)
})

describe('CustomerListPage behaviours', () => {
    it('falls back to a shortened party id when there is no party name', () => {
        renderPage()
        expect(screen.getByText('abcdefgh...')).toBeInTheDocument()
        expect(screen.getByText('Alpha Party')).toBeInTheDocument()
    })

    it('searches via the form by putting the term in the URL, and clearing it removes the filter', () => {
        renderPage()
        const input = screen.getByPlaceholderText(/Search by name/)
        fireEvent.change(input, { target: { value: 'zed' } })
        fireEvent.submit(input.closest('form')!)
        expect(api.useCustomers).toHaveBeenLastCalledWith({ search: 'zed' })
        fireEvent.change(input, { target: { value: '' } })
        fireEvent.submit(input.closest('form')!)
        expect(api.useCustomers).toHaveBeenLastCalledWith(undefined)
    })

    it('reads the initial search from the q query param', () => {
        renderPage('/customers?q=acme')
        expect(api.useCustomers).toHaveBeenCalledWith({ search: 'acme' })
    })

    it('shows an error alert', () => {
        vi.mocked(api.useCustomers).mockReturnValue({ data: undefined, isLoading: false, error: new Error('nope') } as never)
        renderPage()
        expect(screen.getByRole('alert')).toHaveTextContent('Failed to load customers: nope')
    })

    it('deletes only after confirmation', async () => {
        renderPage()
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        await cancelConfirm()
        expect(mutate).not.toHaveBeenCalled()
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        expect(await findConfirmDialog()).toHaveTextContent('Are you sure you want to delete customer "Zed Corp"?')
        await acceptConfirm()
        expect(mutate).toHaveBeenCalledWith('1')
    })

    it('sorts ascending then descending by Name', () => {
        const { container } = renderPage()
        const names = () => Array.from(container.querySelectorAll('.customer-name')).map(e => e.textContent)
        fireEvent.click(screen.getByText('Name'))
        expect(names()).toEqual(['Alpha Ltd', 'Zed Corp'])
        fireEvent.click(screen.getByText('Name'))
        expect(names()).toEqual(['Zed Corp', 'Alpha Ltd'])
    })
})
