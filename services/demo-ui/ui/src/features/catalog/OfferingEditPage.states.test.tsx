import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import OfferingEditPage from './OfferingEditPage'
import * as api from './api'

vi.mock('./api', () => ({ useOffering: vi.fn() }))
vi.mock('./OfferingEditForm', () => ({
    default: ({ offering, isNew }: { offering?: { name: string }; isNew: boolean }) => (
        <div data-testid="form">{isNew ? 'new' : 'edit:' + offering?.name}</div>
    ),
}))

const renderAt = (path: string) => render(
    <MemoryRouter initialEntries={[path]}>
        <Routes>
            <Route path="/catalog/offerings/:id/edit" element={<OfferingEditPage />} />
            <Route path="/catalog/offerings/new" element={<OfferingEditPage />} />
        </Routes>
    </MemoryRouter>,
)

describe('OfferingEditPage states', () => {
    it('shows a loading state while fetching an existing offering', () => {
        vi.mocked(api.useOffering).mockReturnValue({ data: undefined, isLoading: true } as never)
        renderAt('/catalog/offerings/7/edit')
        expect(screen.getByText('Loading offering...')).toBeInTheDocument()
        expect(screen.queryByTestId('form')).not.toBeInTheDocument()
    })

    it('shows not-found with a link back to the list', () => {
        vi.mocked(api.useOffering).mockReturnValue({ data: undefined, isLoading: false } as never)
        renderAt('/catalog/offerings/7/edit')
        expect(screen.getByText('Offering not found')).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Back to Offerings' })).toHaveAttribute('href', '/catalog/offerings')
    })

    it('renders the form for an existing offering with a back link to its details', () => {
        vi.mocked(api.useOffering).mockReturnValue({ data: { id: '7', name: 'X' }, isLoading: false } as never)
        renderAt('/catalog/offerings/7/edit')
        expect(screen.getByTestId('form')).toHaveTextContent('edit:X')
        expect(screen.getByRole('link', { name: /Back to Details/ })).toHaveAttribute('href', '/catalog/offerings/7')
        expect(api.useOffering).toHaveBeenCalledWith('7')
    })

    it('does not fetch when creating', () => {
        vi.mocked(api.useOffering).mockReturnValue({ data: undefined, isLoading: false } as never)
        renderAt('/catalog/offerings/new')
        expect(api.useOffering).toHaveBeenCalledWith(undefined)
        expect(screen.getByTestId('form')).toHaveTextContent('new')
        expect(screen.getByRole('link', { name: /Back to Offerings/ })).toHaveAttribute('href', '/catalog/offerings')
    })
})
