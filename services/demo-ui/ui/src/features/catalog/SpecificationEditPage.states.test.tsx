import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import SpecificationEditPage from './SpecificationEditPage'
import * as api from './api'

vi.mock('./api', () => ({ useSpecification: vi.fn() }))
vi.mock('./SpecificationEditForm', () => ({
    default: ({ specification, isNew }: { specification?: { name: string }; isNew: boolean }) => (
        <div data-testid="form">{isNew ? 'new' : 'edit:' + specification?.name}</div>
    ),
}))

const renderAt = (path: string) => render(
    <MemoryRouter initialEntries={[path]}>
        <Routes>
            <Route path="/catalog/specifications/:id/edit" element={<SpecificationEditPage />} />
            <Route path="/catalog/specifications/new" element={<SpecificationEditPage />} />
        </Routes>
    </MemoryRouter>,
)

describe('SpecificationEditPage states', () => {
    it('shows a loading state while fetching an existing specification', () => {
        vi.mocked(api.useSpecification).mockReturnValue({ data: undefined, isLoading: true } as never)
        renderAt('/catalog/specifications/7/edit')
        expect(screen.getByText('Loading specification...')).toBeInTheDocument()
        expect(screen.queryByTestId('form')).not.toBeInTheDocument()
    })

    it('shows not-found with a link back to the list', () => {
        vi.mocked(api.useSpecification).mockReturnValue({ data: undefined, isLoading: false } as never)
        renderAt('/catalog/specifications/7/edit')
        expect(screen.getByText('Specification not found')).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Back to Specifications' })).toHaveAttribute('href', '/catalog/specifications')
    })

    it('renders the form for an existing specification with a back link to its details', () => {
        vi.mocked(api.useSpecification).mockReturnValue({ data: { id: '7', name: 'X' }, isLoading: false } as never)
        renderAt('/catalog/specifications/7/edit')
        expect(screen.getByTestId('form')).toHaveTextContent('edit:X')
        expect(screen.getByRole('link', { name: /Back to Details/ })).toHaveAttribute('href', '/catalog/specifications/7')
        expect(api.useSpecification).toHaveBeenCalledWith('7')
    })

    it('does not fetch when creating', () => {
        vi.mocked(api.useSpecification).mockReturnValue({ data: undefined, isLoading: false } as never)
        renderAt('/catalog/specifications/new')
        expect(api.useSpecification).toHaveBeenCalledWith(undefined)
        expect(screen.getByTestId('form')).toHaveTextContent('new')
        expect(screen.getByRole('link', { name: /Back to Specifications/ })).toHaveAttribute('href', '/catalog/specifications')
    })
})
