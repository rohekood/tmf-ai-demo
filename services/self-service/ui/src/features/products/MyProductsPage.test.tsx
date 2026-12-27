import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import MyProductsPage from './MyProductsPage'
import * as api from './api'
import * as catalog from '../catalog/api'

vi.mock('./api', async (orig) => ({ ...(await orig<typeof import('./api')>()), useMyProducts: vi.fn(), PRODUCTS_PAGE_SIZE: 2 }))
vi.mock('../catalog/api', () => ({ useOfferings: vi.fn() }))

const refetch = vi.fn()
const rows = [
    { id: 'p1', status: 'created', creationDate: '2026-06-14T09:25:04Z', productOffering: { id: 'o1' }, productCharacteristic: [{ name: 'quantity', value: 3 }] },
    { id: 'p2', status: 'created', creationDate: 'garbage', productOffering: { id: 'o-gone' } },
    { id: 'p3', status: 'created' },
]

function setup(page: unknown[] | undefined, opts: { isLoading?: boolean; error?: Error | null; offerings?: unknown[]; total?: number } = {}) {
    vi.mocked(api.useMyProducts).mockReturnValue({ data: page && { items: page, total: opts.total }, isLoading: opts.isLoading ?? false, error: opts.error ?? null, refetch } as never)
    vi.mocked(catalog.useOfferings).mockReturnValue({ data: opts.offerings } as never)
}
const renderPage = () => render(<MemoryRouter><MyProductsPage /></MemoryRouter>)

beforeEach(() => vi.clearAllMocks())

describe('MyProductsPage', () => {
    it('shows a loading state', () => {
        setup(undefined, { isLoading: true })
        renderPage()
        expect(screen.getByRole('status')).toHaveTextContent('Loading products...')
        expect(screen.queryByRole('navigation', { name: 'Products pages' })).toBeNull()
    })

    it('shows a friendly error state and retries', () => {
        setup(undefined, { error: new Error('down') })
        renderPage()
        expect(screen.getByRole('alert')).toHaveTextContent('Could not load products')
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
        expect(refetch).toHaveBeenCalledTimes(1)
    })

    it('treats a 404 (product inventory not deployed) as not available, without Retry', () => {
        setup(undefined, { error: Object.assign(new Error('nf'), { response: { status: 404 } }) })
        renderPage()
        expect(screen.getByText('My products is not available yet.')).toBeInTheDocument()
        expect(screen.queryByRole('button', { name: 'Retry' })).toBeNull()
        expect(screen.queryByRole('alert')).toBeNull()
    })

    it('shows the empty state for a customer without products', () => {
        setup([])
        renderPage()
        expect(screen.getByText("You don't have any products yet.")).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Check availability' })).toHaveAttribute('href', '/order/qualify')
        expect(screen.queryByRole('navigation', { name: 'Products pages' })).toBeNull()
    })

    it('lists offering name (with id), quantity, status and created date, falling back to the id', () => {
        setup(rows, { offerings: [{ id: 'o1', name: 'Fibre 100' }] })
        renderPage()
        expect(screen.getByText('Fibre 100')).toBeInTheDocument()
        expect(screen.getByText('o1')).toBeInTheDocument()
        expect(screen.getByText('o-gone')).toBeInTheDocument()
        expect(screen.getByText('Unknown offering')).toBeInTheDocument()
        expect(screen.getByText('3')).toBeInTheDocument()
        expect(screen.getByText('14 Jun 2026')).toBeInTheDocument()
        expect(screen.getAllByText('-')).toHaveLength(2)
        expect(screen.getAllByText('created')).toHaveLength(3)
        expect(screen.getByText("3 products")).toBeInTheDocument()
    })

    it('uses ids while the catalog query has no data', () => {
        setup(rows.slice(0, 1))
        renderPage()
        expect(screen.getByText('o1')).toBeInTheDocument()
    })

    it('a full page offers Next, a short page does not; Previous returns', () => {
        setup(rows.slice(0, 2))
        const { rerender } = renderPage()
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 })
        expect(screen.getByRole('button', { name: 'Previous' })).toBeDisabled()
        expect(screen.getByText('Page 1')).toBeInTheDocument()
        expect(screen.queryByText(/in total/)).toBeNull()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 2, limit: 2 })
        setup(rows.slice(2))
        rerender(<MemoryRouter><MyProductsPage /></MemoryRouter>)
        expect(screen.getByText('Page 2')).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
        fireEvent.click(screen.getByRole('button', { name: 'Previous' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 })
    })

    it('past the end shows a way back to the first page', () => {
        setup(rows.slice(0, 2))
        const { rerender } = renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        setup([])
        rerender(<MemoryRouter><MyProductsPage /></MemoryRouter>)
        expect(screen.getByText('No more products.')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Back to the first page' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 })
    })

    it('with the total known: "N in total", an exact last page, no phantom Next', () => {
        setup(rows.slice(0, 2), { total: 4 })
        const { rerender } = renderPage()
        expect(screen.getByText(/Page 1 of 2 \(4 in total\)/)).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Next' })).toBeEnabled()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        setup(rows.slice(0, 2), { total: 4 })
        rerender(<MemoryRouter><MyProductsPage /></MemoryRouter>)
        expect(screen.getByText(/Page 2 of 2 \(4 in total\)/)).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
    })

    it('a full single page whose total equals the page size has no Next and no pager', () => {
        setup(rows.slice(0, 2), { total: 2 })
        renderPage()
        expect(screen.queryByRole('navigation', { name: 'Products pages' })).toBeNull()
    })

    it('past the end with a total of zero still reads "Page 2 of 1"', () => {
        setup(rows.slice(0, 2), { total: 4 })
        const { rerender } = renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        setup([], { total: 0 })
        rerender(<MemoryRouter><MyProductsPage /></MemoryRouter>)
        expect(screen.getByText(/Page 2 of 1 \(0 in total\)/)).toBeInTheDocument()
    })
})
