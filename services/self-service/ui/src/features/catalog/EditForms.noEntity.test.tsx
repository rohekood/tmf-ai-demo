import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import CatalogEditForm from './CatalogEditForm'
import OfferingEditForm from './OfferingEditForm'
import SpecificationEditForm from './SpecificationEditForm'
import * as api from './api'

const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))
vi.mock('./components/CategoryPicker', () => ({
    default: ({ onChange }: { onChange: (ids: string[]) => void }) => (
        <button type="button" onClick={() => onChange(['x'])}>pick</button>
    ),
}))
vi.mock('./components/PriceEditor', () => ({ default: () => null }))
vi.mock('./components/AttachmentManager', () => ({ default: () => null }))
vi.mock('./components/CharacteristicEditor', () => ({ default: () => null }))
vi.mock('./api', () => ({
    useCreateCatalog: vi.fn(), useCatalogUpdate: vi.fn(), useCategories: vi.fn(), useUpdateCategory: vi.fn(),
    useCreateOffering: vi.fn(), useUpdateOffering: vi.fn(), useSpecifications: vi.fn(),
    useCreateSpecification: vi.fn(), useUpdateSpecification: vi.fn(),
}))

const mutation = { mutateAsync: vi.fn(), isPending: false }

beforeEach(() => {
    vi.clearAllMocks()
    for (const k of ['useCreateCatalog', 'useCatalogUpdate', 'useUpdateCategory', 'useCreateOffering', 'useUpdateOffering', 'useCreateSpecification', 'useUpdateSpecification'] as const) {
        ;(api[k] as unknown as ReturnType<typeof vi.fn>).mockReturnValue(mutation)
    }
    ;(api.useCategories as unknown as ReturnType<typeof vi.fn>).mockReturnValue({ data: [] })
    ;(api.useSpecifications as unknown as ReturnType<typeof vi.fn>).mockReturnValue({ data: [] })
})

// Edit mode without a loaded entity is a state the pages guard against; the forms
// must still be inert rather than saving or navigating.
describe('edit forms without an entity', () => {
    it('CatalogEditForm submit does nothing, and category linking is ignored', () => {
        const { container } = render(<MemoryRouter><CatalogEditForm isNew={false} /></MemoryRouter>)
        fireEvent.click(screen.getByText('pick'))
        fireEvent.submit(container.querySelector('form')!)
        expect(mutation.mutateAsync).not.toHaveBeenCalled()
        expect(mockNavigate).not.toHaveBeenCalled()
    })

    it('OfferingEditForm submit does nothing', () => {
        const { container } = render(<MemoryRouter><OfferingEditForm isNew={false} /></MemoryRouter>)
        fireEvent.submit(container.querySelector('form')!)
        expect(mutation.mutateAsync).not.toHaveBeenCalled()
        expect(mockNavigate).not.toHaveBeenCalled()
    })

    it('SpecificationEditForm submit does nothing', () => {
        const { container } = render(<MemoryRouter><SpecificationEditForm isNew={false} /></MemoryRouter>)
        fireEvent.submit(container.querySelector('form')!)
        expect(mutation.mutateAsync).not.toHaveBeenCalled()
        expect(mockNavigate).not.toHaveBeenCalled()
    })
})
