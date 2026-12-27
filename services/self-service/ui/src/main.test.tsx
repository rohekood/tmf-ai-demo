import { describe, it, expect, vi, beforeEach } from 'vitest'
import { isValidElement, StrictMode, type ReactElement } from 'react'

const render = vi.fn()
const createRoot = vi.fn(() => ({ render }))
vi.mock('react-dom/client', () => ({ createRoot }))
vi.mock('./router', () => ({ router: { stub: true } }))

describe('main entry point', () => {
    beforeEach(() => {
        vi.resetModules()
        render.mockClear()
        createRoot.mockClear()
        document.body.innerHTML = '<div id="root"></div>'
    })

    it('mounts the app in StrictMode on #root', async () => {
        const client = await import('./api/client')
        const hold = vi.spyOn(client, 'holdRequestsUntilAuthReady')
        await import('./main')
        expect(hold).toHaveBeenCalledTimes(1)
        expect(createRoot).toHaveBeenCalledWith(document.getElementById('root'))
        expect(render).toHaveBeenCalledTimes(1)
        const tree = render.mock.calls[0][0] as ReactElement
        expect(isValidElement(tree)).toBe(true)
        expect(tree.type).toBe(StrictMode)
    })

    it('refetches every query when auth settles after the readiness timeout', async () => {
        const client = await import('./api/client')
        const query = await import('@tanstack/react-query')
        const invalidate = vi.spyOn(query.QueryClient.prototype, 'invalidateQueries').mockResolvedValue()
        vi.spyOn(console, 'error').mockImplementation(() => {})
        vi.useFakeTimers()
        try {
            await import('./main')
            await vi.advanceTimersByTimeAsync(client.AUTH_READY_TIMEOUT_MS)
            expect(invalidate).not.toHaveBeenCalled()
            client.markAuthReady()
            expect(invalidate).toHaveBeenCalledTimes(1)
        } finally {
            vi.useRealTimers()
            client.markAuthReady()
            client.onLateAuthReady(null)
        }
    })
})
