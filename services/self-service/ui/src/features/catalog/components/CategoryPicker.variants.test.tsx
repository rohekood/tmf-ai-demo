import { render, screen, fireEvent, within } from '@testing-library/react'
import { describe, it, expect, vi } from 'vitest'
import CategoryPicker from './CategoryPicker'
import type { Category } from '../types'

vi.mock('../api', () => ({ useCategories: vi.fn(() => ({ data: [], isLoading: false })) }))
import { useCategories } from '../api'

const cat = (id: string, name: string, catalogId?: string): Category => ({
    id, name, isRoot: true, catalogId, lifecycleStatus: 'Active', validFor: {},
} as Category)

const cats = [cat('1', 'Alpha'), cat('2', 'Beta', 'other-catalog'), cat('3', 'Gamma', 'c1')]

describe('CategoryPicker list variant', () => {
    it('shows empty state and links a category via search', () => {
        const onChange = vi.fn()
        render(<CategoryPicker variant="list" selectedIds={[]} onChange={onChange} categories={cats} />)
        expect(screen.getByText('No categories linked.')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: /Link Category/ }))
        expect(screen.getAllByText('Currently in another catalog')).toHaveLength(2)
        fireEvent.change(screen.getByPlaceholderText('Search categories...'), { target: { value: 'alp' } })
        expect(screen.queryByText('Beta')).not.toBeInTheDocument()
        fireEvent.click(screen.getByText('Alpha'))
        expect(onChange).toHaveBeenCalledWith(['1'])
        // dropdown closes after selecting
        expect(screen.queryByPlaceholderText('Search categories...')).not.toBeInTheDocument()
    })

    it('says so when nothing matches, and cancel closes the dropdown', () => {
        render(<CategoryPicker variant="list" selectedIds={[]} onChange={() => {}} categories={cats} />)
        fireEvent.click(screen.getByRole('button', { name: /Link Category/ }))
        fireEvent.change(screen.getByPlaceholderText('Search categories...'), { target: { value: 'zzz' } })
        expect(screen.getByText('No available categories found')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: /Cancel/ }))
        expect(screen.queryByPlaceholderText('Search categories...')).not.toBeInTheDocument()
    })

    it('lists linked categories and unlinks one', () => {
        const onChange = vi.fn()
        render(<CategoryPicker variant="list" selectedIds={['1', '3']} onChange={onChange} categories={cats} />)
        expect(screen.getByText('Alpha')).toBeInTheDocument()
        expect(screen.getByRole('button', { name: 'Unlink category Gamma' })).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Unlink category Alpha' }))
        expect(onChange).toHaveBeenCalledWith(['3'])
    })

    it('restricts candidates to the given catalog', () => {
        render(<CategoryPicker variant="list" catalogId="c1" selectedIds={[]} onChange={() => {}} categories={cats} />)
        fireEvent.click(screen.getByRole('button', { name: /Link Category/ }))
        const list = document.querySelector('.picker-list') as HTMLElement
        expect(within(list).getByText('Gamma')).toBeInTheDocument()
        expect(within(list).queryByText('Alpha')).not.toBeInTheDocument()
    })

    it('disables linking while categories load', () => {
        vi.mocked(useCategories).mockReturnValueOnce({ data: undefined, isLoading: true } as never)
        render(<CategoryPicker variant="list" selectedIds={[]} onChange={() => {}} />)
        expect(screen.getByRole('button', { name: /Link Category/ })).toBeDisabled()
    })
})

describe('CategoryPicker tags variant extras', () => {
    it('shows owning catalog hint, supports closing, and reports empty options', () => {
        render(<CategoryPicker selectedIds={['1', '2', '3']} onChange={() => {}} categories={cats} />)
        fireEvent.click(screen.getByText('Add to Category'))
        expect(screen.getByText('No additional categories available.')).toBeInTheDocument()
        // header close button
        fireEvent.click(document.querySelector('.picker-header button')!)
        expect(screen.queryByText('Select Category')).not.toBeInTheDocument()
    })

    it('shows "in <catalog>" for categories belonging to a catalog', () => {
        render(<CategoryPicker selectedIds={[]} onChange={() => {}} categories={cats} />)
        fireEvent.click(screen.getByText('Add to Category'))
        expect(screen.getByText('in other-catalog')).toBeInTheDocument()
    })

    it('hides the add button while categories load', () => {
        vi.mocked(useCategories).mockReturnValueOnce({ data: undefined, isLoading: true } as never)
        render(<CategoryPicker selectedIds={[]} onChange={() => {}} />)
        expect(screen.queryByText('Add to Category')).not.toBeInTheDocument()
    })

    it('uses fetched categories when none are provided', () => {
        vi.mocked(useCategories).mockReturnValueOnce({ data: cats, isLoading: false } as never)
        render(<CategoryPicker selectedIds={['1']} onChange={() => {}} />)
        expect(screen.getByText('Alpha')).toBeInTheDocument()
    })
})
