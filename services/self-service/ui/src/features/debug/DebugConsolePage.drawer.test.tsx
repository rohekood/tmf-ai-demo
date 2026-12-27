import { render, screen, fireEvent, act } from '@testing-library/react'
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest'
import DebugConsolePage from './DebugConsolePage'
import { useDebugWebSocket } from './useDebugWebSocket'
import type { DebugMessage } from './types'
import { MessageFeed } from './components/MessageFeed'
import { AppChromeInertContext } from '../../components/layout/appChromeInert'

vi.mock('./useDebugWebSocket')

const messages: DebugMessage[] = [
    { id: 'm1', timestamp: '2023-01-01T12:00:00Z', type: 'event', topic: 'tmf.party.created', payload: { n: 1 }, service: 'party' },
    { id: 'm2', timestamp: '2023-01-01T12:01:00Z', type: 'command', topic: 'tmf.customer.onboard', payload: { who: 'zed' }, service: 'customer' },
]

function setNarrow(narrow: boolean) {
    vi.stubGlobal('matchMedia', (query: string) => ({
        matches: narrow && query === '(max-width: 1024px)',
        media: query,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
    }))
}

beforeEach(() => {
    vi.mocked(useDebugWebSocket).mockReturnValue({
        messages, isConnected: true, status: 'live', reconnectAttempt: 0, clearMessages: vi.fn(), reconnect: vi.fn(), error: null,
    } as never)
})
afterEach(() => { vi.unstubAllGlobals() })

const pane = () => screen.getByRole('region', { name: 'Message details' })
const item = (topic: string) => screen.getByText(topic).closest('[role="option"]') as HTMLElement

describe('debug console detail drawer (<=1024px)', () => {
    it('is closed until a message is selected, then opens, labelled and focused', () => {
        setNarrow(true)
        render(<DebugConsolePage />)
        expect(pane()).not.toHaveClass('is-open')
        fireEvent.click(item('tmf.party.created'))
        expect(pane()).toHaveClass('is-open')
        expect(pane()).toHaveFocus()
    })

    it('Close button closes the drawer and returns focus to the selected message', () => {
        setNarrow(true)
        render(<DebugConsolePage />)
        fireEvent.click(item('tmf.customer.onboard'))
        fireEvent.click(screen.getByRole('button', { name: 'Close' }))
        expect(pane()).not.toHaveClass('is-open')
        expect(item('tmf.customer.onboard')).toHaveFocus()
    })

    it('Escape closes the drawer and returns focus', () => {
        setNarrow(true)
        render(<DebugConsolePage />)
        fireEvent.click(item('tmf.party.created'))
        fireEvent.keyDown(document, { key: 'Escape' })
        expect(pane()).not.toHaveClass('is-open')
        expect(item('tmf.party.created')).toHaveFocus()
    })

    it('ignores other keys and Escape while nothing is selected', () => {
        setNarrow(true)
        render(<DebugConsolePage />)
        fireEvent.keyDown(document, { key: 'Escape' })
        fireEvent.click(item('tmf.party.created'))
        fireEvent.keyDown(document, { key: 'a' })
        expect(pane()).toHaveClass('is-open')
    })

    it('the scrim closes the drawer', () => {
        setNarrow(true)
        const { container } = render(<DebugConsolePage />)
        fireEvent.click(item('tmf.party.created'))
        fireEvent.click(container.querySelector('.console-details-scrim') as HTMLElement)
        expect(pane()).not.toHaveClass('is-open')
    })

    it('does not fail if the previously selected message left the feed', () => {
        setNarrow(true)
        const { rerender } = render(<DebugConsolePage />)
        fireEvent.click(item('tmf.party.created'))
        vi.mocked(useDebugWebSocket).mockReturnValue({
            messages: [], isConnected: true, status: 'live', reconnectAttempt: 0, clearMessages: vi.fn(), reconnect: vi.fn(), error: null,
        } as never)
        rerender(<DebugConsolePage />)
        expect(pane()).not.toHaveClass('is-open')
    })
})

describe('debug console drawer makes the page inert (<=1024px)', () => {
    const inertRegions = (c: HTMLElement) => Array.from(c.querySelectorAll('[inert]'))

    it('inerts the header, filters and feed while open, never the drawer, and releases on close', () => {
        setNarrow(true)
        const { container } = render(<DebugConsolePage />)
        expect(inertRegions(container)).toHaveLength(0)
        fireEvent.click(item('tmf.party.created'))
        const inert = inertRegions(container)
        expect(inert.map((e) => e.className)).toEqual(['console-header', 'console-sidebar', 'console-feed'])
        expect(pane().closest('[inert]')).toBeNull()
        fireEvent.click(screen.getByRole('button', { name: 'Close' }))
        expect(inertRegions(container)).toHaveLength(0)
    })

    it('reacts to the viewport crossing the breakpoint', () => {
        let listener: (() => void) | undefined
        let narrow = false
        vi.stubGlobal('matchMedia', (query: string) => ({
            get matches() { return narrow && query === '(max-width: 1024px)' },
            media: query,
            addEventListener: (_: string, l: () => void) => { listener = l },
            removeEventListener: vi.fn(),
        }))
        const { container } = render(<DebugConsolePage />)
        fireEvent.click(item('tmf.party.created'))
        expect(inertRegions(container)).toHaveLength(0)
        narrow = true
        act(() => listener?.())
        expect(inertRegions(container)).toHaveLength(3)
    })
})

describe('debug console above 1024px', () => {
    it('does not steal focus on select and ignores Escape', () => {
        setNarrow(false)
        render(<DebugConsolePage />)
        fireEvent.click(item('tmf.party.created'))
        expect(pane()).not.toHaveFocus()
        fireEvent.keyDown(document, { key: 'Escape' })
        expect(screen.getByText('tmf.party.created', { selector: '.detail-topic' })).toBeInTheDocument()
        fireEvent.click(screen.getByRole('button', { name: 'Close' }))
        expect(item('tmf.party.created')).toHaveFocus()
    })

    it('Close returns focus to the selected feed item even if focus had moved into the pane', () => {
        setNarrow(false)
        render(<DebugConsolePage />)
        fireEvent.click(item('tmf.customer.onboard'))
        screen.getByRole('button', { name: 'Close' }).focus()
        fireEvent.click(screen.getByRole('button', { name: 'Close' }))
        expect(item('tmf.customer.onboard')).toHaveFocus()
    })

    it('never makes the page inert', () => {
        setNarrow(false)
        const { container } = render(<DebugConsolePage />)
        fireEvent.click(item('tmf.party.created'))
        expect(container.querySelectorAll('[inert]')).toHaveLength(0)
    })

    it('treats a missing matchMedia as wide', () => {
        vi.stubGlobal('matchMedia', undefined)
        render(<DebugConsolePage />)
        fireEvent.click(item('tmf.party.created'))
        expect(pane()).not.toHaveFocus()
    })
})

describe('MessageFeed keyboard selection', () => {
    it('selects with Enter and Space, ignores other keys', () => {
        const onSelect = vi.fn()
        render(<MessageFeed messages={messages} selectedId={null} onSelect={onSelect} />)
        const first = screen.getAllByRole('option')[0]
        expect(first).toHaveAttribute('tabindex', '0')
        fireEvent.keyDown(first, { key: 'Enter' })
        fireEvent.keyDown(first, { key: ' ' })
        fireEvent.keyDown(first, { key: 'x' })
        expect(onSelect).toHaveBeenCalledTimes(2)
    })
})

describe('debug console drawer asks the shell to inert the app chrome (<=1024px)', () => {
    const request = vi.fn()
    const release = vi.fn()
    const wrap = (ui: React.ReactElement) => <AppChromeInertContext.Provider value={{ request }}>{ui}</AppChromeInertContext.Provider>
    beforeEach(() => { request.mockReset(); release.mockReset(); request.mockReturnValue(release) })

    it('requests while the drawer is open and releases on close', () => {
        setNarrow(true)
        render(wrap(<DebugConsolePage />))
        expect(request).not.toHaveBeenCalled()
        fireEvent.click(item('tmf.party.created'))
        expect(request).toHaveBeenCalledTimes(1)
        expect(release).not.toHaveBeenCalled()
        fireEvent.click(screen.getByRole('button', { name: 'Close' }))
        expect(release).toHaveBeenCalledTimes(1)
    })

    it('never requests above 1024px', () => {
        setNarrow(false)
        render(wrap(<DebugConsolePage />))
        fireEvent.click(item('tmf.party.created'))
        expect(request).not.toHaveBeenCalled()
    })
})

describe('focus restore with ids that need CSS escaping', () => {
    it('returns focus to a message whose id contains quotes and brackets', () => {
        const odd: DebugMessage[] = [{ ...messages[0], id: 'a"]b[c' }]
        vi.mocked(useDebugWebSocket).mockReturnValue({
            messages: odd, isConnected: true, status: 'live', reconnectAttempt: 0, clearMessages: vi.fn(), reconnect: vi.fn(), error: null,
        } as never)
        setNarrow(false)
        render(<DebugConsolePage />)
        fireEvent.click(item('tmf.party.created'))
        fireEvent.click(screen.getByRole('button', { name: 'Close' }))
        expect(item('tmf.party.created')).toHaveFocus()
    })
})
