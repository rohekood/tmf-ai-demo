import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import Page from './CustomerListPage'
import * as api from './api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'

vi.mock('./api')

function renderRows(rows: unknown[]) {
    vi.mocked(api.useCustomers).mockReturnValue({ data: rows, isLoading: false, error: null } as never)
    vi.mocked(api.useDeleteCustomer).mockReturnValue({ mutate: vi.fn(), isPending: false } as never)
    return render(<MemoryRouter><ConfirmProvider><Page /></ConfirmProvider></MemoryRouter>)
}

beforeEach(() => vi.clearAllMocks())

describe('CustomerListPage row action names', () => {
    it('uses the row name when there is one', () => {
        renderRows([{ id: 'r1', name: 'Gold', status: 'Active', lifecycleStatus: 'Active', partyId: 'party-1' }])
        expect(screen.getByRole('link', { name: 'View Gold' })).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Edit Gold' })).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Delete Gold' })).toBeInTheDocument()
    })

    it.each([['empty', { id: 'r1', name: '', status: 'Active', lifecycleStatus: 'Active', partyId: 'party-1' }], ['blank', { id: 'r1', name: '  ', status: 'Active', lifecycleStatus: 'Active', partyId: 'party-1' }], ['missing', { id: 'r1', status: 'Active', lifecycleStatus: 'Active', partyId: 'party-1' }]])('falls back to the id for an %s name', (_l, row) => {
        renderRows([row])
        expect(screen.getByRole('link', { name: 'View customer r1' })).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Edit customer r1' })).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Delete customer r1' })).toBeInTheDocument()
        expect(screen.queryByRole('link', { name: /undefined/ })).toBeNull()
    })
})
