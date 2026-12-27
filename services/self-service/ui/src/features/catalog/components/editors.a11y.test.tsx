import { render, screen } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import PriceEditor from './PriceEditor'
import CharacteristicEditor from './CharacteristicEditor'
import AttachmentManager from './AttachmentManager'
import CategoryPicker from './CategoryPicker'
import type { ProductOfferingPrice, ProductSpecCharacteristic } from '../types'

vi.mock('../api', () => ({ useCategories: vi.fn(() => ({ data: [], isLoading: false })) }))

const noop = () => {}

describe('editor selects are named (axe select-name)', () => {
    it('PriceEditor associates each price type select with its Type label', () => {
        const prices = [
            { id: 'a', priceType: 'one_time', price: { unit: 'EUR', value: 1 } },
            { id: 'b', priceType: 'recurring', price: { unit: 'EUR', value: 2 } },
        ] as ProductOfferingPrice[]
        render(<PriceEditor prices={prices} onChange={noop} />)
        const selects = screen.getAllByRole('combobox', { name: 'Type' })
        expect(selects).toHaveLength(2)
        expect(new Set(selects.map((s) => s.id)).size).toBe(2)
    })

    it('CharacteristicEditor associates each value type select with its label, even for names with spaces', () => {
        const chars = {
            'Max Speed': { name: 'Max Speed', valueType: 'number' },
            Color: { name: 'Color', valueType: 'string' },
        } as unknown as Record<string, ProductSpecCharacteristic>
        render(<CharacteristicEditor characteristics={chars} onChange={noop} />)
        const selects = screen.getAllByRole('combobox', { name: 'Value Type' })
        expect(selects).toHaveLength(2)
        for (const s of selects) expect(s.id).not.toMatch(/\s/)
    })
})

describe('editor heading levels and link contrast hooks', () => {
    it('keeps headings in order below the section h2', () => {
        render(<>
            <PriceEditor prices={[]} onChange={noop} />
            <CharacteristicEditor characteristics={{}} onChange={noop} />
            <AttachmentManager attachments={[]} onChange={noop} />
            <CategoryPicker selectedIds={[]} onChange={noop} variant="list" categories={[]} />
        </>)
        expect(screen.getAllByRole('heading', { level: 2 }).map((h) => h.textContent)).toEqual(['Pricing', 'Characteristics', 'Attachments'])
        expect(screen.getByRole('heading', { level: 3, name: 'Categories' })).toBeInTheDocument()
        expect(screen.queryAllByRole('heading', { level: 4 })).toHaveLength(0)
    })

    it('marks the attachment url link for the local contrast colour', () => {
        render(<AttachmentManager attachments={[{ id: 'a1', name: 'b.pdf', url: 'http://x/b.pdf', type: 'Document' } as never]} onChange={noop} />)
        expect(screen.getByRole('link', { name: 'http://x/b.pdf' })).toHaveClass('attachment-link')
    })
})
