import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import CustomerEditPage from './CustomerEditPage'
import * as api from './api'

vi.mock('./api', () => ({ useCustomer: vi.fn() }))
vi.mock('./CustomerEditForm', () => ({ default: ({ customer }: { customer: { name: string } }) => <div data-testid="form">{customer.name}</div> }))

const renderPage = () => render(
    <MemoryRouter initialEntries={['/customers/c1/edit']}>
        <Routes><Route path="/customers/:id/edit" element={<CustomerEditPage />} /></Routes>
    </MemoryRouter>,
)

describe('CustomerEditPage states', () => {
    it('shows a loading state', () => {
        vi.mocked(api.useCustomer).mockReturnValue({ data: undefined, isLoading: true } as never)
        renderPage()
        expect(screen.getByText('Loading customer...')).toBeInTheDocument()
    })
    it('shows not-found with a link back', () => {
        vi.mocked(api.useCustomer).mockReturnValue({ data: undefined, isLoading: false } as never)
        renderPage()
        expect(screen.getByText('Customer not found')).toBeInTheDocument()
        expect(screen.getByRole('link', { name: 'Back to Customers' })).toHaveAttribute('href', '/customers')
    })
    it('renders the form with a back link to details', () => {
        vi.mocked(api.useCustomer).mockReturnValue({ data: { id: 'c1', name: 'Acme' }, isLoading: false } as never)
        renderPage()
        expect(screen.getByTestId('form')).toHaveTextContent('Acme')
        expect(screen.getByRole('link', { name: /Back to Details/ })).toHaveAttribute('href', '/customers/c1')
    })
})
