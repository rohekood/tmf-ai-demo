import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import { MemoryRouter } from 'react-router-dom'
import CustomerEditForm from './CustomerEditForm'
import type { Customer } from './types'

vi.mock('./api', () => ({ useUpdateCustomer: () => ({ mutateAsync: vi.fn(), isPending: false }) }))
vi.mock('../parties/components/PartyPicker', () => ({
    default: ({ value, onChange, customActions }: { value: { id: string } | null; onChange: (p: unknown) => void; customActions?: React.ReactNode }) => (
        <div>
            {customActions}
            <span data-testid="party">{value?.id ?? 'none'}</span>
            <button type="button" onClick={() => onChange({ id: 'p2', '@type': 'Organization', tradingName: 'Beta Ltd' })}>pick</button>
            <button type="button" onClick={() => onChange(null)}>clear</button>
        </div>
    ),
}))

const customer = { id: 'c1', name: 'Acme', status: 'active', partyId: 'p1', partyName: 'Alpha', partyType: 'Individual' } as Customer

describe('CustomerEditForm party selection', () => {
    it('keeps the current party when the picker is cleared', () => {
        render(<MemoryRouter><CustomerEditForm customer={customer} /></MemoryRouter>)
        fireEvent.click(screen.getByText('clear'))
        expect(screen.getByTestId('party')).toHaveTextContent('p1')
    })

    it('switches party and offers a revert back to the original', () => {
        render(<MemoryRouter><CustomerEditForm customer={customer} /></MemoryRouter>)
        expect(screen.queryByRole('button', { name: 'Revert' })).not.toBeInTheDocument()
        fireEvent.click(screen.getByText('pick'))
        expect(screen.getByTestId('party')).toHaveTextContent('p2')
        fireEvent.click(screen.getByRole('button', { name: 'Revert' }))
        expect(screen.getByTestId('party')).toHaveTextContent('p1')
    })
})
