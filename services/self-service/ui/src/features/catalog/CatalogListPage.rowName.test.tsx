import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import Page from './CatalogListPage'
import * as api from './api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'

vi.mock('./api')

function renderRows(rows: unknown[]) {
    vi.mocked(api.useCatalogs).mockReturnValue({ data: rows, isLoading: false, error: null } as never)
    vi.mocked(api.useCatalogDelete).mockReturnValue({ mutate: vi.fn(), isPending: false } as never)
    return render(<MemoryRouter><ConfirmProvider><Page /></ConfirmProvider></MemoryRouter>)
}

beforeEach(() => vi.clearAllMocks())

describe('CatalogListPage row action names', () => {
    it('uses the row name when there is one', () => {
        renderRows([{ id: 'r1', name: 'Gold', status: 'Active', lifecycleStatus: 'Active' }])
        expect(screen.getByRole('link', { name: 'View Gold' })).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Edit Gold' })).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Delete Gold' })).toBeInTheDocument()
    })

    it.each([['empty', { id: 'r1', name: '', status: 'Active', lifecycleStatus: 'Active' }], ['blank', { id: 'r1', name: '  ', status: 'Active', lifecycleStatus: 'Active' }], ['missing', { id: 'r1', status: 'Active', lifecycleStatus: 'Active' }]])('falls back to the id for an %s name', (_l, row) => {
        renderRows([row])
        expect(screen.getByRole('link', { name: 'View catalog r1' })).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Edit catalog r1' })).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Delete catalog r1' })).toBeInTheDocument()
        expect(screen.queryByRole('link', { name: /undefined/ })).toBeNull()
    })
})
