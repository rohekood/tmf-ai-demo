import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import OfferingDetailPage from './OfferingDetailPage'
import * as api from './api'

vi.mock('./api', () => ({ useOffering: vi.fn() }))

const renderPage = () => render(
    <MemoryRouter initialEntries={['/catalog/offerings/o1']}>
        <Routes><Route path="/catalog/offerings/:id" element={<OfferingDetailPage />} /></Routes>
    </MemoryRouter>,
)

describe('OfferingDetailPage with sparse data', () => {
    it('falls back gracefully when optional collections and description are missing', () => {
        vi.mocked(api.useOffering).mockReturnValue({
            data: { id: 'o1', name: 'Bare', lifecycleStatus: 'Draft', validFor: {} }, isLoading: false, error: null,
        } as never)
        renderPage()
        expect(screen.getByText('No description provided.')).toBeInTheDocument()
        expect(screen.getByText('No prices defined for this offering.')).toBeInTheDocument()
        expect(screen.getByRole('region', { name: 'Pricing' }).querySelector('.badge')).toHaveTextContent(/^0\s*items$/)
    })

    it('formats a price with no currency unit as a bare number (no guessed currency) and keys by index when ids are missing', () => {
        vi.mocked(api.useOffering).mockReturnValue({
            data: {
                id: 'o1', name: 'P', description: 'd', lifecycleStatus: 'Active', validFor: {},
                productOfferingPrice: [
                    { priceType: 'one_time', price: { unit: '', value: 10 } },
                    { priceType: 'recurring', price: { unit: 'EUR', value: 5 }, unitOfMeasure: 'month' },
                ],
            }, isLoading: false, error: null,
        } as never)
        renderPage()
        expect(screen.getByText('10.00')).toBeInTheDocument()
        expect(screen.queryByText(/\$/)).not.toBeInTheDocument()
        expect(screen.getByText(/€5\.00.*\/ month/)).toBeInTheDocument()
        expect(screen.getByRole('region', { name: 'Pricing' }).querySelector('.badge')).toHaveTextContent(/^2\s*items$/)
    })
})
