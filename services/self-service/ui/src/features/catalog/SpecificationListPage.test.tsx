import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import { BrowserRouter } from 'react-router-dom'
import SpecificationListPage from './SpecificationListPage'
import * as api from './api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, cancelConfirm, findConfirmDialog } from '../../test/confirmDialog'

vi.mock('./api', () => ({ useSpecifications: vi.fn(), useDeleteSpecification: vi.fn() }))

const rows = [
    { id: 's1', name: 'Router', productNumber: 'PN-1', lifecycleStatus: 'Active', isBundle: true, characteristics: { a: {}, b: {} } },
    { id: 's2', name: 'Cable', productNumber: 'PN-2', lifecycleStatus: 'Draft', isBundle: false },
]

const refetch = vi.fn()

function setup(data: unknown[] | undefined, opts: { isLoading?: boolean; error?: Error | null; mutate?: ReturnType<typeof vi.fn>; isPending?: boolean } = {}) {
    vi.mocked(api.useSpecifications).mockReturnValue({ data, isLoading: opts.isLoading ?? false, error: opts.error ?? null, refetch } as never)
    vi.mocked(api.useDeleteSpecification).mockReturnValue({ mutate: opts.mutate ?? vi.fn(), isPending: opts.isPending ?? false } as never)
}
const renderPage = () => render(<BrowserRouter><ConfirmProvider><SpecificationListPage /></ConfirmProvider></BrowserRouter>)

beforeEach(() => vi.clearAllMocks())
afterEach(() => vi.restoreAllMocks())

describe('SpecificationListPage', () => {
    it('shows a loading state', () => {
        setup(undefined, { isLoading: true })
        renderPage()
        expect(screen.getByRole('status')).toHaveTextContent('Loading specifications...')
    })

    it('shows a friendly error state, not the raw message', () => {
        setup(undefined, { error: new Error('down') })
        renderPage()
        const alert = screen.getByRole('alert')
        expect(alert).toHaveTextContent('Could not load specifications')
        expect(alert).not.toHaveTextContent('down')
    })

    it('retries through refetch, then shows the data once it loads', () => {
        setup(undefined, { error: new Error('down') })
        const { rerender } = renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
        expect(refetch).toHaveBeenCalledTimes(1)
        setup(rows)
        rerender(<BrowserRouter><ConfirmProvider><SpecificationListPage /></ConfirmProvider></BrowserRouter>)
        expect(screen.queryByRole('alert')).toBeNull()
        expect(screen.getByText('2 specifications')).toBeInTheDocument()
    })

    it('shows an empty state with a create CTA', () => {
        setup([])
        renderPage()
        expect(screen.getByText('No product specifications found.')).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Create your first specification' })).toHaveAttribute('href', '/catalog/specifications/new')
    })

    it('renders rows, badges, counts, footer and action links', () => {
        setup(rows)
        renderPage()
        expect(screen.getAllByText('Bundle')).toHaveLength(1)
        expect(screen.getByText('2 items')).toBeInTheDocument()
        expect(screen.getByText('0 items')).toBeInTheDocument()
        expect(screen.getByText('2 specifications')).toBeInTheDocument()
        expect(screen.getAllByTitle('View')[0]).toHaveAttribute('href', '/catalog/specifications/' + (rows[0] as { id: string }).id)
        expect(screen.getAllByTitle('Edit')[0]).toHaveAttribute('href', '/catalog/specifications/' + (rows[0] as { id: string }).id + '/edit')
        expect(screen.getByRole('link', { name: 'View Cable' })).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Edit Router' })).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Delete Router' })).toBeInTheDocument()
    })

    it('filters by search and shows a no-match empty state without a CTA', () => {
        setup(rows)
        renderPage()
        const input = screen.getByPlaceholderText('Search by name or product number...')
        fireEvent.change(input, { target: { value: 'pn-1' } })
        expect(screen.getByText('Router')).toBeInTheDocument()
        expect(screen.queryByText('Cable')).not.toBeInTheDocument()
        fireEvent.change(input, { target: { value: 'zzz' } })
        expect(screen.getByText('No specifications match your search.')).toBeInTheDocument()
        expect(screen.queryByRole('link', { name: 'Create your first specification' })).not.toBeInTheDocument()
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
        expect(await findConfirmDialog()).toHaveTextContent('delete specification')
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
