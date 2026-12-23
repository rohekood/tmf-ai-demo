import { render, screen, fireEvent, waitFor, within } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import LogInteractionModal from './LogInteractionModal'
import * as api from '../api'

vi.mock('../api', () => ({ useLogInteraction: vi.fn() }))
const mutateAsync = vi.fn()
const onClose = vi.fn()

beforeEach(() => {
    vi.clearAllMocks()
    vi.mocked(api.useLogInteraction).mockReturnValue({ mutateAsync, isPending: false } as never)
})

describe('LogInteractionModal extras', () => {
    it('names the close icon button and closes on click', () => {
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        fireEvent.click(screen.getByRole('button', { name: 'Close' }))
        expect(onClose).toHaveBeenCalled()
    })

    it('sends the agent id typed by the user', async () => {
        mutateAsync.mockResolvedValue(undefined)
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        fireEvent.change(screen.getByLabelText('Agent ID'), { target: { value: 'agent-7' } })
        fireEvent.change(screen.getByLabelText('Description'), { target: { value: 'called' } })
        fireEvent.submit(screen.getByLabelText('Description').closest('form')!)
        await waitFor(() => expect(mutateAsync).toHaveBeenCalledWith(expect.objectContaining({ agentId: 'agent-7', customerId: 'c1' })))
        expect(onClose).toHaveBeenCalled()
    })

    it('shows the BFF reason without its trailing correlation id', async () => {
        const id = '6f1c1d0e-0000-4000-8000-000000000002'
        mutateAsync.mockRejectedValueOnce({ response: { status: 502, data: { error: `Interaction store unavailable. Reference: ${id}` } } })
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        fireEvent.change(screen.getByLabelText('Description'), { target: { value: 'called' } })
        fireEvent.submit(screen.getByLabelText('Description').closest('form')!)
        const alert = await screen.findByRole('alert')
        expect(alert).toHaveTextContent('Interaction store unavailable.')
        expect(alert).not.toHaveTextContent(/Reference|6f1c1d0e/)
    })

    it('shows the failure inside the modal, keeps it open and clears the error on the next attempt', async () => {
        mutateAsync.mockRejectedValueOnce(Object.assign(new Error('boom'), { response: { status: 502, data: { error: 'Interaction store unavailable' } } }))
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        fireEvent.change(screen.getByLabelText('Description'), { target: { value: 'called' } })
        fireEvent.submit(screen.getByLabelText('Description').closest('form')!)
        const alert = await screen.findByRole('alert')
        expect(alert).toHaveTextContent('Interaction store unavailable')
        expect(within(screen.getByRole('dialog')).getByRole('alert')).toBe(alert)
        expect(onClose).not.toHaveBeenCalled()

        mutateAsync.mockResolvedValueOnce(undefined)
        fireEvent.submit(screen.getByLabelText('Description').closest('form')!)
        await waitFor(() => expect(onClose).toHaveBeenCalled())
        expect(screen.queryByRole('alert')).not.toBeInTheDocument()
    })

    it('uses a generic message when the server gives no reason', async () => {
        mutateAsync.mockRejectedValue(new Error('fail'))
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        fireEvent.submit(screen.getByLabelText('Description').closest('form')!)
        expect(await screen.findByRole('alert')).toHaveTextContent('Failed to log interaction.')
    })

    it('closes on Escape', () => {
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        fireEvent.keyDown(screen.getByRole('dialog'), { key: 'Escape' })
        expect(onClose).toHaveBeenCalled()
    })

    it('disables submit while pending', () => {
        vi.mocked(api.useLogInteraction).mockReturnValue({ mutateAsync, isPending: true } as never)
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        expect(screen.getByRole('button', { name: 'Log Interaction' })).toBeDisabled()
    })
})
