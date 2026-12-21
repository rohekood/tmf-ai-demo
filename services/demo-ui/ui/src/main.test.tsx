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
})
