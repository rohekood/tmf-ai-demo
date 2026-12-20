import { render, screen, fireEvent } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach } from 'vitest'
import DebugConsolePage from './DebugConsolePage'
import { useDebugWebSocket } from './useDebugWebSocket'
import type { DebugMessage } from './types'

vi.mock('./useDebugWebSocket')

const messages: DebugMessage[] = [
    { id: 'm1', timestamp: '2023-01-01T12:00:00Z', type: 'event', topic: 'tmf.party.created', payload: { n: 1 }, service: 'party', replyTo: 'q.reply' },
    { id: 'm2', timestamp: '2023-01-01T12:01:00Z', type: 'command', topic: 'tmf.customer.onboard', payload: { who: 'zed' }, service: 'customer', correlationId: 'corr-1' },
]
const reconnect = vi.fn()

function mockHook(over: Record<string, unknown> = {}) {
    vi.mocked(useDebugWebSocket).mockReturnValue({
        messages, isConnected: true, status: 'live', reconnectAttempt: 0, clearMessages: vi.fn(), reconnect, error: null, ...over,
    } as never)
}
beforeEach(() => { vi.resetAllMocks(); mockHook() })

describe('DebugConsolePage extras', () => {
    it.each([
        ['connecting', 'Connecting…'],
        ['reconnecting', 'Reconnecting… (3)'],
        ['offline', 'Event stream offline'],
    ])('shows the %s state', (status, text) => {
        mockHook({ isConnected: false, status, reconnectAttempt: 3 })
        render(<DebugConsolePage />)
        expect(screen.getByRole('status')).toHaveTextContent(text)
        expect(screen.getByRole('status')).toHaveClass('disconnected')
    })

    it('offers Retry only when offline', () => {
        mockHook({ isConnected: false, status: 'reconnecting', reconnectAttempt: 1 })
        const { unmount } = render(<DebugConsolePage />)
        expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument()
        unmount()
        mockHook({ isConnected: false, status: 'offline' })
        render(<DebugConsolePage />)
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }))
        expect(reconnect).toHaveBeenCalled()
    })

    it('filters by service and un-filters when the chip is toggled off', () => {
        render(<DebugConsolePage />)
        fireEvent.click(screen.getByRole('button', { name: 'customer' }))
        expect(screen.getAllByRole('listitem')).toHaveLength(1)
        expect(screen.getByText('tmf.customer.onboard')).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'customer' }))
        expect(screen.getAllByRole('listitem')).toHaveLength(2)
    })

    it('combines the type chip toggle on/off', () => {
        render(<DebugConsolePage />)
        fireEvent.click(screen.getByRole('button', { name: 'event' }))
        expect(screen.getAllByRole('listitem')).toHaveLength(1)
        fireEvent.click(screen.getByRole('button', { name: 'event' }))
        expect(screen.getAllByRole('listitem')).toHaveLength(2)
    })

    it('matches search against the payload too', () => {
        render(<DebugConsolePage />)
        fireEvent.change(screen.getByPlaceholderText('Search payload or topic...'), { target: { value: 'zed' } })
        expect(screen.getAllByRole('listitem')).toHaveLength(1)
    })

    it('selects a message to show its details (reply-to, correlation id) and closes them', () => {
        render(<DebugConsolePage />)
        expect(screen.getByText('Select a message to view details')).toBeInTheDocument()
        fireEvent.click(screen.getByText('tmf.party.created'))
        expect(screen.getByText('q.reply')).toBeInTheDocument()
        expect(screen.queryByText('Correlation ID')).not.toBeInTheDocument()
        fireEvent.click(screen.getByTitle('Close'))
        expect(screen.getByText('Select a message to view details')).toBeInTheDocument()
        fireEvent.click(screen.getByText('tmf.customer.onboard'))
        expect(screen.getByText('corr-1')).toBeInTheDocument()
    })
})
