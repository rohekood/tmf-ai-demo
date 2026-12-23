import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import SpecificationDetailPage from './SpecificationDetailPage'
import * as api from './api'

vi.mock('./api', () => ({ useSpecification: vi.fn() }))

describe('SpecificationDetailPage without characteristics', () => {
    it('shows the empty state and a zero count', () => {
        vi.mocked(api.useSpecification).mockReturnValue({
            data: { id: 's1', name: 'Bare', lifecycleStatus: 'Draft', validFor: {} }, isLoading: false, error: null,
        } as never)
        render(
            <MemoryRouter initialEntries={['/catalog/specifications/s1']}>
                <Routes><Route path="/catalog/specifications/:id" element={<SpecificationDetailPage />} /></Routes>
            </MemoryRouter>,
        )
        expect(screen.getByRole('region', { name: 'Characteristics' })).toHaveTextContent(/0\s*items/i)
        expect(screen.getByText('No characteristics defined for this specification.')).toBeInTheDocument()
    })
})
