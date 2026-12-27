import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import CategoryEditPage from './CategoryEditPage'
import * as api from './api'

const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))
vi.mock('./api', () => ({
    useCategory: vi.fn(), useCategories: vi.fn(), useCreateCategory: vi.fn(), useUpdateCategory: vi.fn(),
}))

const parent = { id: 'root-1', name: 'Root', isRoot: true, validFor: {}, lastUpdate: '', lifecycleStatus: 'Active' }
const child = { id: 'cat-9', name: 'Child', parentId: 'root-1', isRoot: false, validFor: {}, lastUpdate: '', lifecycleStatus: 'Active' }

function setup(pending = false) {
    vi.mocked(api.useCategory).mockReturnValue({ data: child, isLoading: false } as never)
    vi.mocked(api.useCategories).mockReturnValue({ data: [parent, child] } as never)
    vi.mocked(api.useCreateCategory).mockReturnValue({ mutateAsync: vi.fn(), isPending: pending } as never)
    vi.mocked(api.useUpdateCategory).mockReturnValue({ mutateAsync: vi.fn(), isPending: false } as never)
}
const renderEdit = () => render(
    <MemoryRouter initialEntries={['/catalog/categories/cat-9/edit']}>
        <Routes><Route path="/catalog/categories/:id/edit" element={<CategoryEditPage />} /></Routes>
    </MemoryRouter>,
)

beforeEach(() => mockNavigate.mockClear())

describe('CategoryEditPage extras', () => {
    it('Back to Categories navigates to the list', () => {
        setup()
        renderEdit()
        fireEvent.click(screen.getByRole('button', { name: /Back to Categories/ }))
        expect(mockNavigate).toHaveBeenCalledWith('/catalog/categories')
    })

    it('ticking "Is Root" clears the parent and unticking keeps it editable', async () => {
        setup()
        renderEdit()
        const parentSelect = screen.getByLabelText('Parent Category') as HTMLSelectElement
        expect(parentSelect.value).toBe('root-1')
        fireEvent.click(screen.getByLabelText('Is Root Category?'))
        await waitFor(() => expect(screen.queryByLabelText('Parent Category')).not.toBeInTheDocument())
        fireEvent.click(screen.getByLabelText('Is Root Category?'))
        expect((screen.getByLabelText('Parent Category') as HTMLSelectElement).value).toBe('')
    })

    it('excludes the category itself from the parent choices', () => {
        setup()
        renderEdit()
        const options = Array.from((screen.getByLabelText('Parent Category') as HTMLSelectElement).options).map(o => o.textContent)
        expect(options).toContain('Root')
        expect(options).not.toContain('Child')
    })

    it('disables the submit button while saving', () => {
        setup(true)
        renderEdit()
        expect(screen.getByRole('button', { name: /Save Changes/ })).toBeDisabled()
    })
})
