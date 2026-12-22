import { render, screen } from '@testing-library/react'
import { describe, it, expect } from 'vitest'
import { MessageFeed } from './MessageFeed'
import type { DebugMessage } from '../types'

const mk = (n: number): DebugMessage => ({
    id: `m${n}`, type: 'event', topic: `topic.${n}`, service: 's', timestamp: new Date(0).toISOString(), payload: {},
})
const list = (...ns: number[]) => ns.map(mk)
const opt = (n: number) => screen.getByText(`topic.${n}`).closest('[role="option"]') as HTMLElement
const noop = () => {}

describe('MessageFeed focus when the focused option disappears', () => {
    it('moves focus to the nearest remaining option when the tail is evicted', () => {
        const { rerender } = render(<MessageFeed messages={list(1, 2, 3, 4, 5)} selectedId={null} onSelect={noop} />)
        opt(5).focus()
        rerender(<MessageFeed messages={list(1, 2, 3, 4)} selectedId={null} onSelect={noop} />)
        expect(opt(4)).toHaveFocus()
        expect(opt(4)).toHaveAttribute('tabindex', '0')
    })

    it('prefers the previous neighbour, falling back to the next one', () => {
        const { rerender } = render(<MessageFeed messages={list(1, 2, 3, 4, 5)} selectedId={null} onSelect={noop} />)
        opt(3).focus()
        rerender(<MessageFeed messages={list(1, 2, 4, 5)} selectedId={null} onSelect={noop} />)
        expect(opt(2)).toHaveFocus()
        opt(1).focus()
        rerender(<MessageFeed messages={list(2, 4, 5)} selectedId={null} onSelect={noop} />)
        expect(opt(2)).toHaveFocus()
    })

    it('finds the nearest survivor when several neighbours go at once (filtered out)', () => {
        const { rerender } = render(<MessageFeed messages={list(1, 2, 3, 4, 5, 6)} selectedId={null} onSelect={noop} />)
        opt(4).focus()
        rerender(<MessageFeed messages={list(1, 5, 6)} selectedId={null} onSelect={noop} />)
        expect(opt(5)).toHaveFocus()
    })

    it('keeps the same position when nothing from the old list survives', () => {
        const { rerender } = render(<MessageFeed messages={list(1, 2, 3)} selectedId={null} onSelect={noop} />)
        opt(2).focus()
        rerender(<MessageFeed messages={list(7, 8)} selectedId={null} onSelect={noop} />)
        expect(opt(8)).toHaveFocus()
    })

    it('leaves focus alone when the focused option stays, or focus was not in the feed', () => {
        const { rerender } = render(<><button>out</button><MessageFeed messages={list(1, 2, 3)} selectedId={null} onSelect={noop} /></>)
        opt(2).focus()
        rerender(<><button>out</button><MessageFeed messages={list(1, 2)} selectedId={null} onSelect={noop} /></>)
        expect(opt(2)).toHaveFocus()
        screen.getByText('out').focus()
        rerender(<><button>out</button><MessageFeed messages={list(1)} selectedId={null} onSelect={noop} /></>)
        expect(screen.getByText('out')).toHaveFocus()
    })

    it('does not refocus after the user blurred the feed and focus is on the page body', async () => {
        const { rerender } = render(<MessageFeed messages={list(1, 2, 3)} selectedId={null} onSelect={noop} />)
        opt(3).focus()
        opt(3).blur()
        await Promise.resolve()
        rerender(<MessageFeed messages={list(1, 2)} selectedId={null} onSelect={noop} />)
        expect(document.body).toHaveFocus()
    })

    it('does nothing when the feed empties', () => {
        const { rerender } = render(<MessageFeed messages={list(1)} selectedId={null} onSelect={noop} />)
        opt(1).focus()
        rerender(<MessageFeed messages={[]} selectedId={null} onSelect={noop} />)
        expect(screen.getByText('No messages captured yet.')).toBeInTheDocument()
    })

    it('does not refocus when the feed was empty and refills', () => {
        const { rerender } = render(<MessageFeed messages={[]} selectedId={null} onSelect={noop} />)
        rerender(<MessageFeed messages={list(1)} selectedId={null} onSelect={noop} />)
        expect(document.body).toHaveFocus()
    })

    it('still refocuses when the browser reports a blur for the removed (disconnected) option', () => {
        const { rerender } = render(<MessageFeed messages={list(1, 2, 3)} selectedId={null} onSelect={noop} />)
        const last = opt(3)
        last.focus()
        // Chromium fires blur/focusout while removing the focused node: by then it is disconnected.
        Object.defineProperty(last, 'isConnected', { get: () => false, configurable: true })
        last.blur()
        delete (last as { isConnected?: boolean }).isConnected
        rerender(<MessageFeed messages={list(1, 2)} selectedId={null} onSelect={noop} />)
        expect(opt(2)).toHaveFocus()
    })

    it('still refocuses when the blur fires while the option is connected, in the same task as the eviction', async () => {
        const { rerender } = render(<MessageFeed messages={list(1, 2, 3)} selectedId={null} onSelect={noop} />)
        opt(3).focus()
        opt(3).blur() // connected at blur time (non-Chromium order) ...
        rerender(<MessageFeed messages={list(1, 2)} selectedId={null} onSelect={noop} />) // ... evicted before the microtask
        expect(opt(2)).toHaveFocus()
        await Promise.resolve()
        expect(opt(2)).toHaveFocus()
    })

    it('a blur caused by moving focus to another option does not clear the new focus tracking', async () => {
        const { rerender } = render(<MessageFeed messages={list(1, 2, 3)} selectedId={null} onSelect={noop} />)
        opt(3).focus()
        opt(2).focus()
        await Promise.resolve()
        rerender(<MessageFeed messages={list(1, 3)} selectedId={null} onSelect={noop} />)
        expect(opt(1)).toHaveFocus()
    })

    it('ignores a late blur microtask after the feed unmounted', async () => {
        const { unmount } = render(<MessageFeed messages={list(1)} selectedId={null} onSelect={noop} />)
        opt(1).focus()
        opt(1).blur()
        unmount()
        await Promise.resolve()
    })
})
