import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import CatalogEditPage from './CatalogEditPage'
import * as api from './api'

vi.mock('./api', () => ({ useCatalog: vi.fn() }))
vi.mock('./CatalogEditForm', () => ({
    default: ({ catalog, isNew }: { catalog?: { name: string }; isNew: boolean }) => (
        <div data-testid="form">{isNew ? 'new' : 'edit:' + catalog?.name}</div>
    ),
}))

const renderAt = (path: string) => render(
    <MemoryRouter initialEntries={[path]}>
        <Routes>
            <Route path="/catalog/catalogs/:id/edit" element={<CatalogEditPage />} />
            <Route path="/catalog/catalogs/new" element={<CatalogEditPage />} />
        </Routes>
    </MemoryRouter>,
)

describe('CatalogEditPage states', () => {
    it('shows a loading state while fetching an existing catalog', () => {
        vi.mocked(api.useCatalog).mockReturnValue({ data: undefined, isLoading: true } as never)
        renderAt('/catalog/catalogs/7/edit')
        expect(screen.getByText('Loading catalog...')).toBeInTheDocument()
        expect(screen.queryByTestId('form')).not.toBeInTheDocument()
    })

    it('shows not-found with a link back to the list', () => {
        vi.mocked(api.useCatalog).mockReturnValue({ data: undefined, isLoading: false } as never)
        renderAt('/catalog/catalogs/7/edit')
        expect(screen.getByText('Catalog not found')).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Back to Catalogs' })).toHaveAttribute('href', '/catalog/catalogs')
    })

    it('renders the form for an existing catalog with a back link to its details', () => {
        vi.mocked(api.useCatalog).mockReturnValue({ data: { id: '7', name: 'X' }, isLoading: false } as never)
        renderAt('/catalog/catalogs/7/edit')
        expect(screen.getByTestId('form')).toHaveTextContent('edit:X')
        expect(screen.getByRole('link', { name: /Back to Details/ })).toHaveAttribute('href', '/catalog/catalogs/7')
        expect(api.useCatalog).toHaveBeenCalledWith('7')
    })

    it('does not fetch when creating', () => {
        vi.mocked(api.useCatalog).mockReturnValue({ data: undefined, isLoading: false } as never)
        renderAt('/catalog/catalogs/new')
        expect(api.useCatalog).toHaveBeenCalledWith(undefined)
        expect(screen.getByTestId('form')).toHaveTextContent('new')
        expect(screen.getByRole('link', { name: /Back to Catalogs/ })).toHaveAttribute('href', '/catalog/catalogs')
    })
})
