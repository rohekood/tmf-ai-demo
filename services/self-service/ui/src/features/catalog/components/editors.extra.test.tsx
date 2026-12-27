import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, afterEach } from 'vitest'
import AttachmentManager from './AttachmentManager'
import CharacteristicEditor from './CharacteristicEditor'
import PriceEditor from './PriceEditor'
import type { ProductOfferingPrice, ProductSpecCharacteristic } from '../types'

afterEach(() => { vi.restoreAllMocks(); vi.unstubAllGlobals() })

describe('AttachmentManager', () => {
    it('names an attachment "Untitled" when the url ends in a slash', () => {
        const onChange = vi.fn()
        vi.spyOn(window, 'prompt').mockReturnValue('http://x.com/dir/')
        vi.stubGlobal('crypto', { randomUUID: () => 'id1' })
        render(<AttachmentManager attachments={[]} onChange={onChange} />)
        fireEvent.click(screen.getByText('Add Attachment'))
        expect(onChange).toHaveBeenCalledWith([expect.objectContaining({ id: 'id1', name: 'Untitled' })])
    })

    it('ignores a cancelled prompt', () => {
        const onChange = vi.fn()
        vi.spyOn(window, 'prompt').mockReturnValue(null)
        render(<AttachmentManager attachments={[]} onChange={onChange} />)
        fireEvent.click(screen.getByText('Add Attachment'))
        expect(onChange).not.toHaveBeenCalled()
    })
})

describe('CharacteristicEditor edits', () => {
    const chars: Record<string, ProductSpecCharacteristic> = {
        Color: { name: 'Color', valueType: 'string', configurable: true },
    }
    it('changes value type and description', () => {
        const onChange = vi.fn()
        render(<CharacteristicEditor characteristics={chars} onChange={onChange} />)
        fireEvent.change(screen.getByRole('combobox'), { target: { value: 'boolean' } })
        expect(onChange).toHaveBeenLastCalledWith({ Color: { ...chars.Color, valueType: 'boolean' } })
        fireEvent.change(screen.getByPlaceholderText('Briefly describe this characteristic...'), { target: { value: 'hue' } })
        expect(onChange).toHaveBeenLastCalledWith({ Color: { ...chars.Color, description: 'hue' } })
    })
})

describe('PriceEditor edits', () => {
    const prices: ProductOfferingPrice[] = [
        { priceType: 'recurring', price: { unit: 'EUR', value: 5 } },
    ]
    it('edits the currency unit and unit of measure, and treats a non-numeric amount as 0', () => {
        const onChange = vi.fn()
        render(<PriceEditor prices={prices} onChange={onChange} />)
        const unitInput = screen.getAllByRole('textbox')[0]
        fireEvent.change(unitInput, { target: { value: 'USD' } })
        expect(onChange).toHaveBeenLastCalledWith([{ ...prices[0], price: { unit: 'USD', value: 5 } }])
        fireEvent.change(screen.getByPlaceholderText('month'), { target: { value: 'year' } })
        expect(onChange).toHaveBeenLastCalledWith([{ ...prices[0], unitOfMeasure: 'year' }])
        fireEvent.change(screen.getByRole('spinbutton'), { target: { value: '' } })
        expect(onChange).toHaveBeenLastCalledWith([{ ...prices[0], price: { unit: 'EUR', value: 0 } }])
    })
})
