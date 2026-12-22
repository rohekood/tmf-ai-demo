import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { BrowserRouter } from 'react-router-dom'
import OfferingListPage from './OfferingListPage'
import * as api from './api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, cancelConfirm, findConfirmDialog } from '../../test/confirmDialog'

vi.mock('./api', () => ({ useOfferings: vi.fn(), useDeleteOffering: vi.fn() }))

const rows = [
    { id: 'o1', name: 'Fibre 100', description: 'fast', lifecycleStatus: 'Active', isSellable: true, productOfferingPrice: [{ id: 'p' }, { id: 'q' }] },
    { id: 'o2', name: 'Copper', description: 'slow', lifecycleStatus: 'Draft', isSellable: false },
]

function setup(data: unknown[] | undefined, opts: { isLoading?: boolean; error?: Error | null; mutate?: ReturnType<typeof vi.fn>; isPending?: boolean } = {}) {
    vi.mocked(api.useOfferings).mockReturnValue({ data, isLoading: opts.isLoading ?? false, error: opts.error ?? null } as never)
    vi.mocked(api.useDeleteOffering).mockReturnValue({ mutate: opts.mutate ?? vi.fn(), isPending: opts.isPending ?? false } as never)
}
const renderPage = () => render(<BrowserRouter><ConfirmProvider><OfferingListPage /></ConfirmProvider></BrowserRouter>)

beforeEach(() => vi.clearAllMocks())
afterEach(() => vi.restoreAllMocks())

describe('OfferingListPage', () => {
    it('shows a loading state', () => {
        setup(undefined, { isLoading: true })
        renderPage()
        expect(screen.getByRole('status')).toHaveTextContent('Loading offerings...')
    })

    it('shows an error state', () => {
        setup(undefined, { error: new Error('down') })
        renderPage()
        expect(screen.getByRole('alert')).toHaveTextContent('Failed to load offerings: down')
    })

    it('shows an empty state with a create CTA', () => {
        setup([])
        renderPage()
        expect(screen.getByText('No product offerings found.')).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Create your first offering' })).toHaveAttribute('href', '/catalog/offerings/new')
    })

    it('renders rows, badges, counts, footer and action links', () => {
        setup(rows)
        renderPage()
        expect(screen.getAllByText('Sellable')).toHaveLength(1)
        expect(screen.getByText('2 prices')).toBeInTheDocument()
        expect(screen.getByText('0 prices')).toBeInTheDocument()
        expect(screen.getByText('2 offerings')).toBeInTheDocument()
        expect(screen.getAllByTitle('View')[0]).toHaveAttribute('href', '/catalog/offerings/' + (rows[0] as { id: string }).id)
        expect(screen.getAllByTitle('Edit')[0]).toHaveAttribute('href', '/catalog/offerings/' + (rows[0] as { id: string }).id + '/edit')
        expect(screen.getByRole('link', { name: 'View Copper' })).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Edit Fibre 100' })).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Delete Fibre 100' })).toBeInTheDocument()
    })

    it('filters by search and shows a no-match empty state without a CTA', () => {
        setup(rows)
        renderPage()
        const input = screen.getByPlaceholderText('Search by name or description...')
        fireEvent.change(input, { target: { value: 'fast' } })
        expect(screen.getByText('Fibre 100')).toBeInTheDocument()
        expect(screen.queryByText('Copper')).not.toBeInTheDocument()
        fireEvent.change(input, { target: { value: 'zzz' } })
        expect(screen.getByText('No offerings match your search.')).toBeInTheDocument()
        expect(screen.queryByRole('link', { name: 'Create your first offering' })).not.toBeInTheDocument()
    })

    it('cycles sorting asc then desc on the Name header', () => {
        setup(rows)
        const { container } = renderPage()
        const names = () => Array.from(container.querySelectorAll('.spec-name')).map(e => e.textContent)
        fireEvent.click(screen.getByText('Name'))
        const asc = names()
        expect(asc).toEqual([...asc].sort())
        fireEvent.click(screen.getByText('Name'))
        expect(names()).toEqual([...asc].reverse())
    })

    it('deletes after confirmation and not when cancelled', async () => {
        const mutate = vi.fn()
        setup(rows, { mutate })
        renderPage()
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        expect(await findConfirmDialog()).toHaveTextContent('delete offering')
        await cancelConfirm()
        expect(mutate).not.toHaveBeenCalled()
        fireEvent.click(screen.getAllByTitle('Delete')[0])
        await acceptConfirm()
        expect(mutate).toHaveBeenCalledWith((rows[0] as { id: string }).id)
    })

    it('disables delete while a delete is pending', () => {
        setup(rows, { isPending: true })
        renderPage()
        expect(screen.getAllByTitle('Delete')[0]).toBeDisabled()
    })
})
