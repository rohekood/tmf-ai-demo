import { render, screen, fireEvent, waitFor } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import { MemoryRouter, Route, Routes } from 'react-router-dom'
import PartyFormPage from './PartyFormPage'
import * as api from './api'

const mockNavigate = vi.fn()
vi.mock('react-router-dom', async () => ({
    ...(await vi.importActual<typeof import('react-router-dom')>('react-router-dom')),
    useNavigate: () => mockNavigate,
}))
vi.mock('./api', () => ({ useParty: vi.fn(), useCreateParty: vi.fn(), useUpdateParty: vi.fn() }))

const create = vi.fn()
const update = vi.fn()
function setup(party?: unknown) {
    vi.mocked(api.useParty).mockReturnValue({ data: party, isLoading: false } as never)
    vi.mocked(api.useCreateParty).mockReturnValue({ mutateAsync: create, isPending: false } as never)
    vi.mocked(api.useUpdateParty).mockReturnValue({ mutateAsync: update, isPending: false } as never)
}
const renderNew = () => render(
    <MemoryRouter initialEntries={['/parties/new']}>
        <Routes><Route path="/parties/new" element={<PartyFormPage />} /></Routes>
    </MemoryRouter>,
)
const renderEdit = () => render(
    <MemoryRouter initialEntries={['/parties/p1/edit']}>
        <Routes><Route path="/parties/:id/edit" element={<PartyFormPage />} /></Routes>
    </MemoryRouter>,
)

beforeEach(() => { vi.clearAllMocks(); create.mockResolvedValue({}); update.mockResolvedValue({}) })

describe('PartyFormPage extras', () => {
    it('switching back to Individual and entering a birth date is sent in the payload', async () => {
        setup()
        renderNew()
        fireEvent.click(screen.getByLabelText(/Organization/))
        expect(screen.getByLabelText(/Trading Name/)).toBeInTheDocument()
        fireEvent.click(screen.getByLabelText(/Individual/))
        fireEvent.change(screen.getByLabelText(/Given Name/), { target: { value: 'Ann' } })
        fireEvent.change(screen.getByLabelText(/Family Name/), { target: { value: 'Lee' } })
        fireEvent.change(screen.getByLabelText('Birth Date'), { target: { value: '1990-05-17' } })
        fireEvent.submit(document.getElementById('party-form')!)
        await waitFor(() => expect(create).toHaveBeenCalled())
        expect(create).toHaveBeenCalledWith(expect.objectContaining({
            '@type': 'Individual', givenName: 'Ann', familyName: 'Lee', birthDate: '1990-05-17',
            middleName: undefined, contactMediums: undefined,
        }))
        expect(mockNavigate).toHaveBeenCalledWith('/parties')
    })

    it('edits an existing Organization without optional fields and keeps its id in the update', async () => {
        setup({ id: 'p1', '@type': 'Organization', tradingName: 'Acme', isLegalEntity: false, status: 'Active' })
        renderEdit()
        expect(screen.getByDisplayValue('Acme')).toBeInTheDocument()
        fireEvent.submit(document.getElementById('party-form')!)
        await waitFor(() => expect(update).toHaveBeenCalled())
        expect(update).toHaveBeenCalledWith(expect.objectContaining({
            id: 'p1', '@type': 'Organization', tradingName: 'Acme', isLegalEntity: false, organizationType: undefined,
        }))
    })

    it('shows an email type for a stored contact medium without a type', () => {
        setup({
            id: 'p1', '@type': 'Individual', givenName: 'A', familyName: 'B', status: 'Active',
            contactMediums: [{ id: 'c1', value: 'a@b.c', preferred: false }],
        })
        renderEdit()
        const selects = screen.getAllByRole('combobox') as HTMLSelectElement[]
        expect(selects.some(s => s.value === 'email')).toBe(true)
    })
})
