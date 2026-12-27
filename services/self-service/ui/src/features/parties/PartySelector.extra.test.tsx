import { render, screen, fireEvent, within } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import PartySelector from './PartySelector'
import * as api from './api'

vi.mock('./api', () => ({ useParties: vi.fn() }))

const parties = [
    { id: 'p1', '@type': 'Individual', givenName: 'Zed', familyName: 'Doe', status: 'Active', identifications: [{ identificationType: 'ID', identificationId: '123' }] },
    { id: 'p2', '@type': 'Organization', tradingName: 'Acme', status: 'Active' },
    { id: 'p3', '@type': 'Individual', givenName: 'Amy', familyName: 'Poe', status: 'Active', identifications: [] },
]

const setup = (data: unknown[] = parties, isLoading = false) =>
    vi.mocked(api.useParties).mockReturnValue({ data, isLoading } as never)

beforeEach(() => { vi.resetAllMocks(); setup() })

const names = () => screen.getAllByRole('button').filter(b => b.tagName === 'TR').map(r => within(r).getByText(/Zed Doe|Acme|Amy Poe/).textContent)

describe('PartySelector extras', () => {
    it('shows the first identification or "No ID"', () => {
        render(<PartySelector onSelect={vi.fn()} />)
        expect(screen.getByText('ID: 123')).toBeInTheDocument()
        expect(screen.getAllByText('No ID')).toHaveLength(2)
    })

    it('marks the selected party with a check and a selected class', () => {
        const { container } = render(<PartySelector selectedPartyId="p2" onSelect={vi.fn()} />)
        expect(container.querySelectorAll('tr.selected')).toHaveLength(1)
        expect(container.querySelectorAll('svg.text-success')).toHaveLength(1)
    })

    it('searches active parties by name', () => {
        render(<PartySelector onSelect={vi.fn()} />)
        expect(api.useParties).toHaveBeenLastCalledWith({ status: 'Active' })
        fireEvent.change(screen.getByPlaceholderText('Search by name...'), { target: { value: 'ac' } })
        expect(api.useParties).toHaveBeenLastCalledWith({ givenName: 'ac', tradingName: 'ac', status: 'Active' })
    })

    it('selects with Enter and Space, ignores other keys, and by click', () => {
        const onSelect = vi.fn()
        render(<PartySelector onSelect={onSelect} />)
        const row = screen.getByText('Acme').closest('tr')!
        fireEvent.keyDown(row, { key: 'Enter' })
        fireEvent.keyDown(row, { key: ' ' })
        fireEvent.keyDown(row, { key: 'a' })
        expect(onSelect).toHaveBeenCalledTimes(2)
        expect(onSelect).toHaveBeenCalledWith(parties[1])
        fireEvent.click(row)
        expect(onSelect).toHaveBeenCalledTimes(3)
    })

    it('sorts by identifier (given name for people, trading name for organizations), asc then desc', () => {
        render(<PartySelector onSelect={vi.fn()} />)
        fireEvent.click(screen.getByText('Identifier'))
        expect(names()).toEqual(['Acme', 'Amy Poe', 'Zed Doe'])
        fireEvent.click(screen.getByText('Identifier'))
        expect(names()).toEqual(['Zed Doe', 'Amy Poe', 'Acme'])
    })

    it('shows loading and empty states', () => {
        setup([], true)
        const { unmount } = render(<PartySelector onSelect={vi.fn()} />)
        expect(screen.getByText('Loading...')).toBeInTheDocument()
        unmount()
        setup([], false)
        render(<PartySelector onSelect={vi.fn()} />)
        expect(screen.getByText('No parties found.')).toBeInTheDocument()
    })
})
