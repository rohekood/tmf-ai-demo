import { render, screen, fireEvent, waitFor } from '@testing-library/react'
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

    it('logs the error and keeps the modal open when saving fails', async () => {
        const err = vi.spyOn(console, 'error').mockImplementation(() => {})
        mutateAsync.mockRejectedValue(new Error('fail'))
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        fireEvent.submit(screen.getByLabelText('Description').closest('form')!)
        await waitFor(() => expect(err).toHaveBeenCalledWith('Failed to log interaction', expect.any(Error)))
        expect(onClose).not.toHaveBeenCalled()
        err.mockRestore()
    })

    it('disables submit while pending', () => {
        vi.mocked(api.useLogInteraction).mockReturnValue({ mutateAsync, isPending: true } as never)
        render(<LogInteractionModal customerId="c1" onClose={onClose} />)
        expect(screen.getByRole('button', { name: 'Log Interaction' })).toBeDisabled()
    })
})
