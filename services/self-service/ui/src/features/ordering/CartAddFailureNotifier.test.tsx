import { describe, it, expect, vi, beforeEach } from 'vitest'
import { render, act, screen } from '@testing-library/react'
import { QueryClient, QueryClientProvider } from '@tanstack/react-query'
import { NotificationProvider } from '../../design-system/components/common/ToastProvider'
import { CartAddFailureNotifier } from './CartAddFailureNotifier'
import type { LiveEvent } from '../events/useEventsWebSocket'

const hook = vi.hoisted(() => ({ onEvent: undefined as ((e: LiveEvent) => void) | undefined }))
vi.mock('../events/useEventsWebSocket', () => ({
    useEventsWebSocket: (onEvent: (e: LiveEvent) => void) => {
        hook.onEvent = onEvent
        return { events: [], status: 'live', isConnected: true }
    },
}))

let queryClient: QueryClient
beforeEach(() => {
    queryClient = new QueryClient()
    hook.onEvent = undefined
})

function mount() {
    return render(
        <NotificationProvider>
            <QueryClientProvider client={queryClient}>
                <CartAddFailureNotifier />
            </QueryClientProvider>
        </NotificationProvider>,
    )
}

describe('CartAddFailureNotifier', () => {
    it('renders nothing of its own', () => {
        const { container } = mount()
        expect(container.querySelector('.toast-container')?.children).toHaveLength(0)
    })

    it('toasts why the item was not added and refetches that cart', () => {
        const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
        mount()

        act(() => hook.onEvent!({ eventType: 'evt.cart.item.add_failed', cartId: 'c1', reason: 'PRICE_NOT_SYNCED' }))

        expect(screen.getByRole('alert')).toHaveTextContent(/The item was not added to your cart: its price is not available yet/)
        expect(invalidate).toHaveBeenCalledWith({ queryKey: ['cart', 'c1'] })
    })

    it('refetches every cart when the event names none', () => {
        const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
        mount()

        act(() => hook.onEvent!({ eventType: 'evt.cart.item.add_failed', reason: 'QUALIFICATION_SESSION_EXPIRED' }))

        expect(screen.getByRole('alert')).toHaveTextContent(/availability check has expired/)
        expect(invalidate).toHaveBeenCalledWith({ queryKey: ['cart'] })
    })

    it('ignores every other event', () => {
        const invalidate = vi.spyOn(queryClient, 'invalidateQueries').mockResolvedValue()
        mount()

        act(() => hook.onEvent!({ sagaId: 's1', status: 'PROCESSING' }))

        expect(screen.queryByRole('alert')).toBeNull()
        expect(invalidate).not.toHaveBeenCalled()
    })
})
