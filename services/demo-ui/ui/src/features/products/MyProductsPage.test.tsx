import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import MyProductsPage from './MyProductsPage'
import * as api from './api'
import * as catalog from '../catalog/api'

vi.mock('./api', () => ({ useMyProducts: vi.fn(), PRODUCTS_PAGE_SIZE: 2 }))
vi.mock('../catalog/api', () => ({ useOfferings: vi.fn() }))

const refetch = vi.fn()
const rows = [
    { id: 'p1', status: 'created', creationDate: '2026-06-14T09:25:04Z', productOffering: { id: 'o1' }, productCharacteristic: [{ name: 'quantity', value: 3 }] },
    { id: 'p2', status: 'created', creationDate: 'garbage', productOffering: { id: 'o-gone' } },
    { id: 'p3', status: 'created' },
]

function setup(page: { products: unknown[]; total?: number } | undefined, opts: { isLoading?: boolean; error?: Error | null; offerings?: unknown[] } = {}) {
    vi.mocked(api.useMyProducts).mockReturnValue({ data: page, isLoading: opts.isLoading ?? false, error: opts.error ?? null, refetch } as never)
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

    it('shows the empty state for a customer without products', () => {
        setup({ products: [], total: 0 })
        renderPage()
        expect(screen.getByText("You don't have any products yet.")).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Check availability' })).toHaveAttribute('href', '/order/qualify')
        expect(screen.queryByRole('navigation', { name: 'Products pages' })).toBeNull()
    })

    it('lists offering name (with id), quantity, status and created date, falling back to the id', () => {
        setup({ products: rows, total: 3 }, { offerings: [{ id: 'o1', name: 'Fibre 100' }] })
        renderPage()
        expect(screen.getByText('Fibre 100')).toBeInTheDocument()
        expect(screen.getByText('o1')).toBeInTheDocument()
        expect(screen.getByText('o-gone')).toBeInTheDocument()
        expect(screen.getByText('Unknown offering')).toBeInTheDocument()
        expect(screen.getByText('3')).toBeInTheDocument()
        expect(screen.getByText('14 Jun 2026')).toBeInTheDocument()
        expect(screen.getAllByText('-')).toHaveLength(2)
        expect(screen.getAllByText('created')).toHaveLength(3)
        expect(screen.getByText('3 products')).toBeInTheDocument()
    })

    it('uses ids while the catalog query has no data', () => {
        setup({ products: rows.slice(0, 1) })
        renderPage()
        expect(screen.getByText('o1')).toBeInTheDocument()
    })

    it('pages with Previous and Next using the total', () => {
        setup({ products: rows.slice(0, 2), total: 5 })
        renderPage()
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 })
        expect(screen.getByRole('button', { name: 'Previous' })).toBeDisabled()
        expect(screen.getByText('5 products in total')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 2, limit: 2 })
        fireEvent.click(screen.getByRole('button', { name: 'Previous' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 })
    })

    it('without a total, a full page offers Next and a short page does not', () => {
        setup({ products: rows.slice(0, 2) })
        const { rerender } = renderPage()
        expect(screen.getByRole('button', { name: 'Next' })).toBeEnabled()
        expect(screen.queryByText(/in total/)).toBeNull()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        setup({ products: rows.slice(2) })
        rerender(<MemoryRouter><MyProductsPage /></MemoryRouter>)
        expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
        expect(screen.getByRole('button', { name: 'Previous' })).toBeEnabled()
    })

    it('the last page of a known total disables Next', () => {
        setup({ products: rows.slice(0, 2), total: 3 })
        const { rerender } = renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        setup({ products: rows.slice(2), total: 3 })
        rerender(<MemoryRouter><MyProductsPage /></MemoryRouter>)
        expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
    })

    it('past the end shows a way back to the first page', () => {
        setup({ products: rows.slice(0, 2), total: 5 })
        const { rerender } = renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        setup({ products: [], total: 5 })
        rerender(<MemoryRouter><MyProductsPage /></MemoryRouter>)
        expect(screen.getByText('No more products.')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Back to the first page' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 })
    })
})
