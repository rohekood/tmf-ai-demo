import { render, screen, fireEvent, act } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import MyProductsPage from './MyProductsPage'
import * as api from './api'
import * as catalog from '../catalog/api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, findConfirmDialog } from '../../test/confirmDialog'

vi.mock('./api', async (orig) => ({ ...(await orig<typeof import('./api')>()), useMyProducts: vi.fn(), useTerminateProduct: vi.fn(), PRODUCTS_PAGE_SIZE: 2 }))
vi.mock('../recommendations/RecommendationsSection', () => ({
    RecommendationsSection: () => <div data-testid="recs" />,
}))
vi.mock('../catalog/api', () => ({ useOfferings: vi.fn() }))

const refetch = vi.fn()
const mutate = vi.fn()

function mockTerminate(state: { isPending?: boolean; isError?: boolean; error?: unknown; variables?: string } = {}) {
    vi.mocked(api.useTerminateProduct).mockReturnValue({ mutate, ...state } as unknown as ReturnType<typeof api.useTerminateProduct>)
}
const rows = [
    { id: 'p1', status: 'created', creationDate: '2026-06-14T09:25:04Z', productOffering: { id: 'o1' }, productCharacteristic: [{ name: 'quantity', value: 3 }] },
    { id: 'p2', status: 'created', creationDate: 'garbage', productOffering: { id: 'o-gone' } },
    { id: 'p3', status: 'created' },
]

function setup(page: unknown[] | undefined, opts: { isLoading?: boolean; error?: Error | null; offerings?: unknown[]; total?: number } = {}) {
    vi.mocked(api.useMyProducts).mockReturnValue({ data: page && { items: page, total: opts.total }, isLoading: opts.isLoading ?? false, error: opts.error ?? null, refetch } as never)
    vi.mocked(catalog.useOfferings).mockReturnValue({ data: opts.offerings } as never)
}
const page = () => <ConfirmProvider><MemoryRouter><MyProductsPage /></MemoryRouter></ConfirmProvider>
const renderPage = () => render(page())

beforeEach(() => {
    vi.clearAllMocks()
    mockTerminate()
})

describe('MyProductsPage', () => {
    it('shows a loading state', () => {
        setup(undefined, { isLoading: true })
        renderPage()
        expect(screen.getByRole('status')).toHaveTextContent('Loading products...')
        expect(screen.queryByRole('navigation', { name: 'Products pages' })).toBeNull()
    })

    it('shows the recommended offers under the products', () => {
        setup(rows)
        renderPage()
        expect(screen.getByTestId('recs')).toBeInTheDocument()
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
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 }, true, expect.any(Function))
        expect(screen.getByRole('button', { name: 'Previous' })).toBeDisabled()
        expect(screen.getByText('Page 1')).toBeInTheDocument()
        expect(screen.queryByText(/in total/)).toBeNull()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 2, limit: 2 }, true, expect.any(Function))
        setup(rows.slice(2))
        rerender(page())
        expect(screen.getByText('Page 2')).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Next' })).toBeDisabled()
        fireEvent.click(screen.getByRole('button', { name: 'Previous' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 }, true, expect.any(Function))
    })

    it('past the end shows a way back to the first page', () => {
        setup(rows.slice(0, 2))
        const { rerender } = renderPage()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        setup([])
        rerender(page())
        expect(screen.getByText('No more products.')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Back to the first page' }))
        expect(api.useMyProducts).toHaveBeenLastCalledWith({ offset: 0, limit: 2 }, true, expect.any(Function))
    })

    it('with the total known: "N in total", an exact last page, no phantom Next', () => {
        setup(rows.slice(0, 2), { total: 4 })
        const { rerender } = renderPage()
        expect(screen.getByText(/Page 1 of 2 \(4 in total\)/)).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Next' })).toBeEnabled()
        fireEvent.click(screen.getByRole('button', { name: 'Next' }))
        setup(rows.slice(0, 2), { total: 4 })
        rerender(page())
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
        rerender(page())
        expect(screen.getByText(/Page 2 of 1 \(0 in total\)/)).toBeInTheDocument()
    })

    describe('ending a product', () => {
        const active = [
            { id: 'p1', status: 'active', productOffering: { id: 'o1' } },
            { id: 'p2', status: 'terminated', productOffering: { id: 'o1' } },
            { id: 'p3', status: 'active' },
        ]
        const offerings = [{ id: 'o1', name: 'Fibre 100' }]

        it('offers End product on every product that has not ended, named for assistive technology', () => {
            setup(active, { offerings })
            renderPage()
            expect(screen.getByRole('button', { name: 'End product Fibre 100' })).toBeInTheDocument()
            expect(screen.getByRole('button', { name: 'End product this product' })).toBeInTheDocument()
            expect(screen.getAllByRole('button', { name: /^End product/ })).toHaveLength(2)
        })

        it('falls back to the offering id while the catalog has no name', () => {
            setup(active.slice(0, 1))
            renderPage()
            expect(screen.getByRole('button', { name: 'End product o1' })).toBeInTheDocument()
        })

        it('states the credit rule in the confirmation and ends nothing before the customer confirms', async () => {
            setup(active, { offerings })
            renderPage()
            fireEvent.click(screen.getByRole('button', { name: 'End product Fibre 100' }))
            const dialog = await findConfirmDialog()
            expect(dialog).toHaveAccessibleName('End Fibre 100?')
            const text = dialog.textContent ?? ''
            expect(text).toMatch(/credit for the unused days of the billing period already started/i)
            expect(text).toMatch(/day you end the product counts as used/i)
            expect(text).toMatch(/credit is applied when your next bill is made/i)
            expect(text).toMatch(/more than what is due on that bill, the rest stays on your account as credit and offsets your future bills/i)
            expect(text).toMatch(/not paid back to your card automatically/i)
            expect(text).toMatch(/contact support/i)
            expect(text).not.toMatch(/you can ask for a refund|appears on your next bill/i)
            expect(text).toMatch(/cannot be restarted/i)
            expect(screen.getByRole('button', { name: 'Keep product' })).toHaveFocus()
            expect(mutate).not.toHaveBeenCalled()
        })

        it('keeps the product when the dialog is dismissed', async () => {
            setup(active, { offerings })
            renderPage()
            fireEvent.click(screen.getByRole('button', { name: 'End product Fibre 100' }))
            await findConfirmDialog()
            await act(async () => { fireEvent.click(screen.getByRole('button', { name: 'Keep product' })) })
            expect(mutate).not.toHaveBeenCalled()
        })

        it('ends the confirmed product, then shows Ending and the notice, and polls until the list catches up', async () => {
            setup(active, { offerings })
            mutate.mockImplementation((_id, opts) => opts.onSuccess())
            renderPage()
            fireEvent.click(screen.getByRole('button', { name: 'End product Fibre 100' }))
            await acceptConfirm('End product')
            expect(mutate).toHaveBeenCalledWith('p1', expect.anything())
            expect(screen.getByRole('status')).toHaveTextContent('Fibre 100 is being ended. Any credit for its unused days will be applied when your next bill is made.')
            expect(screen.getByRole('status')).toHaveFocus()
            expect(screen.getByText('Ending...')).toBeInTheDocument()
            expect(screen.queryByRole('button', { name: 'End product Fibre 100' })).toBeNull()
            const poll = vi.mocked(api.useMyProducts).mock.lastCall![2] as (page: unknown) => unknown
            expect(poll({ items: active, total: 3 })).toBe(2000)
            expect(poll({ items: [{ ...active[0], status: 'terminated' }], total: 1 })).toBe(false)
            expect(poll(undefined)).toBe(false)
        })

        it('stops polling once the list shows the product terminated', async () => {
            setup(active.slice(0, 1), { offerings })
            mutate.mockImplementation((_id, opts) => opts.onSuccess())
            const { rerender } = renderPage()
            fireEvent.click(screen.getByRole('button', { name: 'End product Fibre 100' }))
            await acceptConfirm('End product')
            setup([{ ...active[0], status: 'terminated' }], { offerings })
            rerender(page())
            expect(screen.queryByText('Ending...')).toBeNull()
            expect(screen.queryByRole('button', { name: /^End product/ })).toBeNull()
        })

        it('shows the busy button on the product being ended and disables the others', () => {
            mockTerminate({ isPending: true, variables: 'p1' })
            setup(active, { offerings })
            renderPage()
            expect(screen.getByRole('button', { name: 'End product Fibre 100' })).toBeDisabled()
            expect(screen.getByRole('button', { name: 'End product Fibre 100' })).toHaveAttribute('aria-busy', 'true')
            expect(screen.getByRole('button', { name: 'End product this product' })).not.toHaveAttribute('aria-busy')
            expect(screen.getByRole('button', { name: 'End product this product' })).toBeDisabled()
        })

        it('shows the server reason of a refusal in an alert and moves focus to it', () => {
            mockTerminate({ isError: true, error: { response: { data: { error: 'This product cannot be ended right now.' } } } })
            setup(active, { offerings })
            renderPage()
            expect(screen.getByRole('alert')).toHaveTextContent('This product cannot be ended right now.')
            expect(screen.getByRole('alert')).toHaveFocus()
        })

        it('falls back to a generic message when the failure carries no reason', () => {
            mockTerminate({ isError: true, error: new Error('network') })
            setup(active, { offerings })
            renderPage()
            expect(screen.getByRole('alert')).toHaveTextContent('We could not end your product.')
        })
    })
})
