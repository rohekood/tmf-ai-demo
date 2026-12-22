import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DELETION_POLL_INTERVAL_MS, useDeletionPolling } from './useDeletionPolling'
import { createQueryWrapper } from '../../test/queryWrapper'
import { advancePolling } from '../../test/advancePolling'

const getMock = vi.fn()
vi.mock('../../api/client', () => ({ apiClient: { get: (...a: unknown[]) => getMock(...a) } }))
const showToast = vi.fn()
vi.mock('../../design-system/components/common/Toast', () => ({ useNotification: () => ({ showToast }) }))

const onSettled = vi.fn()

function setup(options: { maxAttempts?: number; initialDelayMs?: number } = {}) {
    const { wrapper } = createQueryWrapper()
    const hook = renderHook(
        () => useDeletionPolling({ maxAttempts: 3, onSettled, ...options }),
        { wrapper },
    )
    return hook
}

const startPolling = async (hook: ReturnType<typeof setup>, id = 'p1') => {
    act(() => hook.result.current.start(id))
    await advancePolling(0)
}

beforeEach(() => {
    vi.useFakeTimers()
    vi.clearAllMocks()
})
afterEach(() => vi.useRealTimers())

describe('useDeletionPolling outcomes', () => {
    it('reports Deleted with a success toast and stops polling', async () => {
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        const hook = setup()
        expect(hook.result.current.deletingId).toBeNull()
        await startPolling(hook)
        expect(getMock).toHaveBeenCalledWith('/api/parties/p1')
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Party deleted successfully', 'success')
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
        expect(hook.result.current.deletingId).toBeNull()
        await advancePolling(10 * DELETION_POLL_INTERVAL_MS)
        expect(getMock).toHaveBeenCalledTimes(1)
        expect(onSettled).toHaveBeenCalledTimes(1)
    })

    it('reports Active as a failure', async () => {
        getMock.mockResolvedValue({ data: { status: 'Active' } })
        const hook = setup()
        await startPolling(hook)
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Deletion failed: Party has active linked customers.', 'error')
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'active' })
    })

    it('reports any other status', async () => {
        getMock.mockResolvedValue({ data: { status: 'Archived' } })
        const hook = setup()
        await startPolling(hook)
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Deletion ended with status: Archived', 'info')
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'ended', status: 'Archived' })
    })

    it('keeps polling every interval while DeletionPending, then settles', async () => {
        getMock
            .mockResolvedValueOnce({ data: { status: 'DeletionPending' } })
            .mockResolvedValueOnce({ data: { status: 'DeletionPending' } })
            .mockResolvedValueOnce({ data: { status: 'Deleted' } })
        const hook = setup()
        await startPolling(hook)
        expect(hook.result.current.deletingId).toBe('p1')
        expect(getMock).toHaveBeenCalledTimes(1)
        await advancePolling(DELETION_POLL_INTERVAL_MS - 1)
        expect(getMock).toHaveBeenCalledTimes(1)
        await advancePolling(1)
        expect(getMock).toHaveBeenCalledTimes(2)
        expect(onSettled).not.toHaveBeenCalled()
        await advancePolling(DELETION_POLL_INTERVAL_MS - 10)
        expect(getMock).toHaveBeenCalledTimes(2)
        await advancePolling(10 + 5) // the interval counts from when the previous result landed, a tick or so later
        await advancePolling(0)
        expect(getMock).toHaveBeenCalledTimes(3)
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
    })

    it('treats a 404 as deleted', async () => {
        getMock.mockRejectedValue({ response: { status: 404 } })
        const hook = setup()
        await startPolling(hook)
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Party deleted successfully', 'success')
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
    })

    it('times out after maxAttempts checks that all say DeletionPending', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        const hook = setup({ maxAttempts: 3 })
        await startPolling(hook)
        await advancePolling(10 * DELETION_POLL_INTERVAL_MS)
        expect(getMock).toHaveBeenCalledTimes(3)
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Deletion operation timed out. Please check status manually.', 'info')
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'timeout' })
        expect(hook.result.current.deletingId).toBeNull()
    })

    it.each([
        ['an HTTP 500', { response: { status: 500 } }],
        ['a plain Error', new Error('network')],
        ['a string rejection', 'offline'],
        ['an object without a response', { message: 'x' }],
    ])('logs and toasts %s without retrying', async (_name, rejection) => {
        const consoleError = vi.spyOn(console, 'error').mockImplementation(() => {})
        getMock.mockRejectedValue(rejection)
        const hook = setup()
        await startPolling(hook)
        await advancePolling(5 * DELETION_POLL_INTERVAL_MS)
        expect(getMock).toHaveBeenCalledTimes(1)
        expect(consoleError).toHaveBeenCalledWith('Error checking status', rejection)
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Error checking deletion status', 'error')
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'error' })
        consoleError.mockRestore()
    })

    it('can be started again for the same party after it settled', async () => {
        getMock.mockResolvedValue({ data: { status: 'Active' } })
        const hook = setup()
        await startPolling(hook)
        await startPolling(hook)
        expect(getMock).toHaveBeenCalledTimes(2)
        expect(onSettled).toHaveBeenCalledTimes(2)
    })
})

describe('useDeletionPolling initial delay and cleanup', () => {
    it('waits initialDelayMs before the first check', async () => {
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        const hook = setup({ initialDelayMs: 500 })
        await startPolling(hook)
        expect(hook.result.current.deletingId).toBe('p1')
        await advancePolling(499)
        expect(getMock).not.toHaveBeenCalled()
        await advancePolling(1)
        await advancePolling(0)
        expect(getMock).toHaveBeenCalledTimes(1)
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
    })

    it('does not poll after unmount, mid-poll', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        const hook = setup({ maxAttempts: 10 })
        await startPolling(hook)
        expect(getMock).toHaveBeenCalledTimes(1)
        hook.unmount()
        await advancePolling(10 * DELETION_POLL_INTERVAL_MS)
        expect(getMock).toHaveBeenCalledTimes(1)
        expect(showToast).not.toHaveBeenCalled()
        expect(onSettled).not.toHaveBeenCalled()
    })

    it('does not check at all when unmounted during the initial delay', async () => {
        const clear = vi.spyOn(globalThis, 'clearTimeout')
        const hook = setup({ initialDelayMs: 500 })
        await startPolling(hook)
        const pending = vi.getTimerCount()
        clear.mockClear()
        hook.unmount()
        expect(clear).toHaveBeenCalled() // the delay timer is cleared, not left to fire
        expect(vi.getTimerCount()).toBeLessThanOrEqual(pending)
        await advancePolling(5000)
        expect(getMock).not.toHaveBeenCalled()
        expect(onSettled).not.toHaveBeenCalled()
    })

    it('a restart for another party drops the previous party poll', async () => {
        getMock.mockImplementation(async (url: string) => ({
            data: { status: url.endsWith('/p1') ? 'DeletionPending' : 'Deleted' },
        }))
        const hook = setup({ maxAttempts: 10 })
        await startPolling(hook, 'p1')
        await startPolling(hook, 'p2')
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
        getMock.mockClear()
        await advancePolling(5 * DELETION_POLL_INTERVAL_MS)
        expect(getMock).not.toHaveBeenCalled()
    })
})
