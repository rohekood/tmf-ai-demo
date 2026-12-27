import { act } from '@testing-library/react';
import { vi } from 'vitest';

/**
 * Advance fake timers for a TanStack Query polling test. React only flushes state updates when an
 * act() scope exits, and each flush can start the next step (a delay timer enabling the query, a
 * result reaching an effect), so after the requested time this runs several zero-length ticks, each
 * in its own act(), to let the whole chain settle. Needs vi.useFakeTimers().
 */
export async function advancePolling(ms: number) {
    await act(async () => { await vi.advanceTimersByTimeAsync(ms); });
    for (let i = 0; i < 6; i++) {
        await act(async () => { await vi.advanceTimersByTimeAsync(0); });
    }
}
