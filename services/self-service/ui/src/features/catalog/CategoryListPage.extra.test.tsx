import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import CategoryListPage from './CategoryListPage'
import * as api from './api'
import { ConfirmProvider } from '../../components/dialogs/ConfirmProvider'
import { acceptConfirm, cancelConfirm } from '../../test/confirmDialog'

const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))
const mutateAsync = vi.fn()
vi.mock('./api', () => ({ useCategories: vi.fn(), useDeleteCategory: vi.fn() }))

const cats = [
    { id: '1', name: 'Electronics', description: 'gadgets', isRoot: true },
    { id: '2', name: 'Laptops', isRoot: false, parentId: '1' },
]

beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(api.useCategories).mockReturnValue({ data: cats, isLoading: false, isError: false } as never)
    vi.mocked(api.useDeleteCategory).mockReturnValue({ mutateAsync } as never)
})
const renderPage = () => render(<MemoryRouter><ConfirmProvider><CategoryListPage /></ConfirmProvider></MemoryRouter>)

describe('CategoryListPage extras', () => {
    it('shows description, expands and collapses children', () => {
        renderPage()
        expect(screen.getByText('gadgets')).toBeInTheDocument()
        fireEvent.click(screen.getByLabelText('Expand Electronics'))
        expect(screen.getByText('Laptops')).toBeInTheDocument()
        fireEvent.click(screen.getByLabelText('Collapse Electronics'))
        expect(screen.queryByText('Laptops')).not.toBeInTheDocument()
    })

    it('disables deleting a category that still has children', () => {
        renderPage()
        expect(screen.getByTitle('Remove sub-categories first')).toBeDisabled()
    })

    it('deletes a leaf after confirmation only', async () => {
        vi.mocked(api.useCategories).mockReturnValue({ data: [cats[0]], isLoading: false, isError: false } as never)
        renderPage()
        fireEvent.click(screen.getByTitle('Delete category'))
        await cancelConfirm()
        expect(mutateAsync).not.toHaveBeenCalled()
        fireEvent.click(screen.getByTitle('Delete category'))
        await acceptConfirm()
        await waitFor(() => expect(mutateAsync).toHaveBeenCalledWith('1'))
    })

    it('New Category navigates to the create page', () => {
        renderPage()
        fireEvent.click(screen.getByRole('button', { name: /New Category/ }))
        expect(mockNavigate).toHaveBeenCalledWith('/catalog/categories/new')
    })

    it('shows an error state', () => {
        vi.mocked(api.useCategories).mockReturnValue({ data: undefined, isLoading: false, isError: true } as never)
        renderPage()
        expect(screen.getByText('Error loading categories.')).toBeInTheDocument()
    })
})
