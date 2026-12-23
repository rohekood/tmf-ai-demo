import { act, renderHook } from '@testing-library/react'
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest'
import { DELETION_POLL_INTERVAL_MS, __resetDeletionPollsForTests, useDeletionPolling } from './useDeletionPolling'
import { advancePolling } from '../../test/advancePolling'

const getMock = vi.fn()
vi.mock('../../api/client', () => ({ apiClient: { get: (...a: unknown[]) => getMock(...a) } }))
const showToast = vi.fn()
vi.mock('../../design-system/components/common/Toast', () => ({ useNotification: () => ({ showToast }) }))

const onSettled = vi.fn()
const onOutcome = vi.fn()

function setup(options: { maxAttempts?: number; initialDelayMs?: number } = {}) {
    return renderHook(() => useDeletionPolling({ maxAttempts: 3, onSettled, onOutcome, ...options }))
}

const startPolling = async (hook: ReturnType<typeof setup>, id = 'p1') => {
    act(() => hook.result.current.start(id))
    await advancePolling(0)
}

beforeEach(() => {
    vi.useFakeTimers()
    vi.clearAllMocks()
})
afterEach(() => {
    vi.useRealTimers()
    __resetDeletionPollsForTests()
})

describe('useDeletionPolling outcomes', () => {
    it('reports Deleted with a success toast and stops polling', async () => {
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        const hook = setup()
        expect(hook.result.current.isPolling('p1')).toBe(false)
        await startPolling(hook)
        expect(getMock).toHaveBeenCalledWith('/api/parties/p1')
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Party deleted successfully', 'success')
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
        expect(hook.result.current.isPolling('p1')).toBe(false)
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
        expect(hook.result.current.isPolling('p1')).toBe(true)
        expect(getMock).toHaveBeenCalledTimes(1)
        await advancePolling(DELETION_POLL_INTERVAL_MS - 1)
        expect(getMock).toHaveBeenCalledTimes(1)
        await advancePolling(1)
        expect(getMock).toHaveBeenCalledTimes(2)
        expect(onSettled).not.toHaveBeenCalled()
        await advancePolling(DELETION_POLL_INTERVAL_MS - 10)
        expect(getMock).toHaveBeenCalledTimes(2)
        await advancePolling(10)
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
        expect(hook.result.current.isPolling('p1')).toBe(false)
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

    it('calls onOutcome and onSettled with the same outcome', async () => {
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        const hook = setup()
        await startPolling(hook)
        expect(onOutcome).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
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

describe('useDeletionPolling initial delay', () => {
    it('waits initialDelayMs before the first check', async () => {
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        const hook = setup({ initialDelayMs: 500 })
        await startPolling(hook)
        expect(hook.result.current.isPolling('p1')).toBe(true)
        await advancePolling(499)
        expect(getMock).not.toHaveBeenCalled()
        await advancePolling(1)
        expect(getMock).toHaveBeenCalledTimes(1)
        expect(onSettled).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
    })
})

describe('useDeletionPolling outlives the page', () => {
    it('still toasts and calls onOutcome when unmounted mid-poll, but not onSettled', async () => {
        getMock
            .mockResolvedValueOnce({ data: { status: 'DeletionPending' } })
            .mockResolvedValueOnce({ data: { status: 'DeletionPending' } })
            .mockResolvedValueOnce({ data: { status: 'Deleted' } })
        const hook = setup({ maxAttempts: 10 })
        await startPolling(hook)
        hook.unmount()
        await advancePolling(5 * DELETION_POLL_INTERVAL_MS)
        expect(getMock).toHaveBeenCalledTimes(3)
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Party deleted successfully', 'success')
        expect(onOutcome).toHaveBeenCalledExactlyOnceWith({ kind: 'deleted' })
        expect(onSettled).not.toHaveBeenCalled()
    })

    it('delivers the timeout toast after unmount', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        const hook = setup({ maxAttempts: 3 })
        await startPolling(hook)
        hook.unmount()
        await advancePolling(10 * DELETION_POLL_INTERVAL_MS)
        expect(getMock).toHaveBeenCalledTimes(3)
        expect(showToast).toHaveBeenCalledExactlyOnceWith('Deletion operation timed out. Please check status manually.', 'info')
        expect(onOutcome).toHaveBeenCalledExactlyOnceWith({ kind: 'timeout' })
    })

    it('does not poll the same party twice', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        const hook = setup({ maxAttempts: 3 })
        await startPolling(hook)
        await startPolling(hook)
        const other = setup({ maxAttempts: 3 })
        await startPolling(other)
        expect(getMock).toHaveBeenCalledTimes(1)
        await advancePolling(10 * DELETION_POLL_INTERVAL_MS)
        expect(getMock).toHaveBeenCalledTimes(3)
        expect(onOutcome).toHaveBeenCalledTimes(1)
    })

    it('leaves no timers behind once settled', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        const hook = setup({ maxAttempts: 2, initialDelayMs: 100 })
        await startPolling(hook)
        await advancePolling(10 * DELETION_POLL_INTERVAL_MS)
        expect(onOutcome).toHaveBeenCalledTimes(1)
        expect(vi.getTimerCount()).toBe(0)
    })

    it('a finished poll of one party does not clear the busy flag of another', async () => {
        getMock.mockImplementation(async (url: string) => ({
            data: { status: url.endsWith('/p1') ? 'Deleted' : 'DeletionPending' },
        }))
        const hook = setup({ maxAttempts: 10 })
        act(() => {
            hook.result.current.start('p1')
            hook.result.current.start('p2')
        })
        await advancePolling(0)
        expect(hook.result.current.isPolling('p1')).toBe(false)
        expect(hook.result.current.isPolling('p2')).toBe(true)
        hook.unmount()
        await advancePolling(20 * DELETION_POLL_INTERVAL_MS)
    })
})

describe('useDeletionPolling isPolling identity', () => {
    it('is unchanged across rerenders while no poll starts or ends', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        const hook = setup({ maxAttempts: 10 })
        const idle = hook.result.current.isPolling
        hook.rerender()
        expect(hook.result.current.isPolling).toBe(idle)
        await startPolling(hook)
        const busy = hook.result.current.isPolling
        hook.rerender()
        expect(hook.result.current.isPolling).toBe(busy)
    })

    it('changes when a poll starts and when it ends, so memoised rows refresh', async () => {
        getMock
            .mockResolvedValueOnce({ data: { status: 'DeletionPending' } })
            .mockResolvedValueOnce({ data: { status: 'Deleted' } })
        const hook = setup({ maxAttempts: 10 })
        const before = hook.result.current.isPolling
        await startPolling(hook)
        const during = hook.result.current.isPolling
        expect(during).not.toBe(before)
        expect(during('p1')).toBe(true)
        await advancePolling(DELETION_POLL_INTERVAL_MS)
        const after = hook.result.current.isPolling
        expect(after).not.toBe(during)
        expect(after('p1')).toBe(false)
    })

    it('keeps the same identity when a poll ends after the registry was already reset', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        const hook = setup()
        await startPolling(hook)
        act(() => { __resetDeletionPollsForTests() })
        const before = hook.result.current.isPolling
        getMock.mockResolvedValue({ data: { status: 'Deleted' } })
        await advancePolling(DELETION_POLL_INTERVAL_MS)
        expect(onSettled).toHaveBeenCalledTimes(1)
        expect(hook.result.current.isPolling).toBe(before)
    })

    it('lets a mounted hook see a running poll as stopped after the registry is reset', async () => {
        getMock.mockResolvedValue({ data: { status: 'DeletionPending' } })
        const hook = setup({ maxAttempts: 10 })
        await startPolling(hook)
        expect(hook.result.current.isPolling('p1')).toBe(true)
        act(() => { __resetDeletionPollsForTests() })
        expect(hook.result.current.isPolling('p1')).toBe(false)
    })
})
