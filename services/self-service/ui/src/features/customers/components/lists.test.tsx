import { render, screen } from '@testing-library/react'
import { describe, it, expect } from 'vitest'
import MarketSegmentsList from './MarketSegmentsList'
import PaymentMethodsList from './PaymentMethodsList'
import RelatedPartiesList from './RelatedPartiesList'
import type { MarketSegment, PaymentMethod, RelatedParty } from '../types'

describe('customer detail lists', () => {
    it('MarketSegmentsList shows empty text for none or undefined, else name and category', () => {
        const { rerender } = render(<MarketSegmentsList items={[]} />)
        expect(screen.getByText('No market segments')).toBeInTheDocument()
        rerender(<MarketSegmentsList items={undefined as unknown as MarketSegment[]} />)
        expect(screen.getByText('No market segments')).toBeInTheDocument()
        rerender(<MarketSegmentsList items={[{ id: '1', name: 'SME', category: 'B2B' } as MarketSegment]} />)
        expect(screen.getByText('SME (B2B)')).toBeInTheDocument()
    })

    it('PaymentMethodsList marks only the default method', () => {
        const { rerender } = render(<PaymentMethodsList items={[]} />)
        expect(screen.getByText('No payment methods')).toBeInTheDocument()
        rerender(<PaymentMethodsList items={undefined as unknown as PaymentMethod[]} />)
        expect(screen.getByText('No payment methods')).toBeInTheDocument()
        rerender(<PaymentMethodsList items={[
            { id: '1', type: 'Card', token: 'tok1', isDefault: true } as PaymentMethod,
            { id: '2', type: 'Bank', token: 'tok2', isDefault: false } as PaymentMethod,
        ]} />)
        expect(screen.getByText('Card')).toBeInTheDocument()
        expect(screen.getByText('tok2')).toBeInTheDocument()
        expect(screen.getAllByText('Default')).toHaveLength(1)
    })

    it('RelatedPartiesList shows name and role', () => {
        const { rerender } = render(<RelatedPartiesList items={[]} />)
        expect(screen.getByText('No related parties')).toBeInTheDocument()
        rerender(<RelatedPartiesList items={undefined as unknown as RelatedParty[]} />)
        expect(screen.getByText('No related parties')).toBeInTheDocument()
        rerender(<RelatedPartiesList items={[{ id: '1', name: 'Jane', role: 'Parent' } as RelatedParty]} />)
        expect(screen.getByText('Jane')).toBeInTheDocument()
        expect(screen.getByText('Parent')).toBeInTheDocument()
    })
})
