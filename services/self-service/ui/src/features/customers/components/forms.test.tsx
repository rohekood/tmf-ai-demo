import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import MarketSegmentsForm from './MarketSegmentsForm'
import PaymentMethodsForm from './PaymentMethodsForm'
import RelatedPartiesForm from './RelatedPartiesForm'

vi.mock('../../parties/components/PartyPicker', () => ({
    default: ({ value, onChange }: { value: { id: string; name?: string } | null; onChange: (p: unknown) => void }) => (
        <div>
            <span data-testid="picked">{value ? `${value.id}:${value.name}` : 'none'}</span>
            <button type="button" onClick={() => onChange({ id: 'p9', '@type': 'Individual', givenName: 'Ann', familyName: 'Lee' })}>choose</button>
            <button type="button" onClick={() => onChange(null)}>clear</button>
        </div>
    ),
}))

describe('MarketSegmentsForm', () => {
    it('adds a blank segment', () => {
        const onChange = vi.fn()
        render(<MarketSegmentsForm items={[]} onChange={onChange} />)
        expect(screen.getByText('No market segments added')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: /Add Segment/ }))
        expect(onChange).toHaveBeenCalledWith([{ name: '', category: '' }])
    })

    it('edits name and category and removes the right row', () => {
        const onChange = vi.fn()
        const items = [{ name: 'a', category: 'x' }, { name: 'b', category: 'y' }]
        render(<MarketSegmentsForm items={items} onChange={onChange} />)
        fireEvent.change(screen.getByLabelText('Segment Name', { selector: '#ms-name-1' }), { target: { value: 'B2' } })
        expect(onChange).toHaveBeenLastCalledWith([items[0], { name: 'B2', category: 'y' }])
        fireEvent.change(screen.getByLabelText('Category', { selector: '#ms-cat-0' }), { target: { value: 'Z' } })
        expect(onChange).toHaveBeenLastCalledWith([{ name: 'a', category: 'Z' }, items[1]])
        expect(screen.getByRole('button', { name: 'Remove market segment 2' })).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Remove market segment 1' }))
        expect(onChange).toHaveBeenLastCalledWith([items[1]])
    })
})

describe('PaymentMethodsForm', () => {
    const items = [
        { type: 'Card', token: 't1', isDefault: false, details: '{}' },
        { type: 'Bank', token: 't2', isDefault: true, details: '{}' },
    ]
    it('adds a blank, non-default method', () => {
        const onChange = vi.fn()
        render(<PaymentMethodsForm items={[]} onChange={onChange} />)
        expect(screen.getByText('No payment methods added')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: /Add Method/ }))
        expect(onChange).toHaveBeenCalledWith([{ type: '', token: '', isDefault: false, details: '{}' }])
    })
    it('edits token, toggles default and removes a row', () => {
        const onChange = vi.fn()
        render(<PaymentMethodsForm items={items} onChange={onChange} />)
        fireEvent.change(document.getElementById('pm-type-0')!, { target: { value: 'Debit' } })
        expect(onChange).toHaveBeenLastCalledWith([{ ...items[0], type: 'Debit' }, items[1]])
        fireEvent.change(document.getElementById('pm-token-1')!, { target: { value: 'zz' } })
        expect(onChange).toHaveBeenLastCalledWith([items[0], { ...items[1], token: 'zz' }])
        fireEvent.click(document.getElementById('pm-default-0')!)
        expect(onChange).toHaveBeenLastCalledWith([{ ...items[0], isDefault: true }, items[1]])
        expect(screen.getByRole('button', { name: 'Remove payment method 1' })).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Remove payment method 2' }))
        expect(onChange).toHaveBeenLastCalledWith([items[0]])
    })
})

describe('RelatedPartiesForm', () => {
    it('adds a blank related party', () => {
        const onChange = vi.fn()
        render(<RelatedPartiesForm items={[]} onChange={onChange} />)
        expect(screen.getByText('No related parties added')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: /Add Party/ }))
        expect(onChange).toHaveBeenCalledWith([{ relatedPartyId: '', role: '', name: '' }])
    })

    it('shows the picked party, picks one, clears it, edits role and removes', () => {
        const onChange = vi.fn()
        const items = [{ relatedPartyId: 'p1', role: 'Parent', name: 'Old' }, { relatedPartyId: '', role: '', name: '' }]
        render(<RelatedPartiesForm items={items} onChange={onChange} />)
        expect(screen.getAllByTestId('picked').map(e => e.textContent)).toEqual(['p1:Old', 'none'])
        fireEvent.click(screen.getAllByText('choose')[1])
        expect(onChange).toHaveBeenLastCalledWith([items[0], { relatedPartyId: 'p9', role: '', name: 'Ann Lee' }])
        fireEvent.click(screen.getAllByText('clear')[0])
        expect(onChange).toHaveBeenLastCalledWith([{ relatedPartyId: '', role: 'Parent', name: '' }, items[1]])
        fireEvent.change(document.getElementById('rp-role-1')!, { target: { value: 'Partner' } })
        expect(onChange).toHaveBeenLastCalledWith([items[0], { ...items[1], role: 'Partner' }])
        expect(screen.getByRole('button', { name: 'Remove related party 2' })).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Remove related party 1' }))
        expect(onChange).toHaveBeenLastCalledWith([items[1]])
    })
})
