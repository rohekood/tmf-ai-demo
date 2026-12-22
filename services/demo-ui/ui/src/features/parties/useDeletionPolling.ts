import { useCallback, useEffect, useEffectEvent, useMemo, useRef, useState } from 'react';
import { useQuery } from '@tanstack/react-query';
import { apiClient } from '../../api/client';
import { useNotification } from '../../design-system/components/common/Toast';

/** Gap between two status checks while the party is still DeletionPending. */
export const DELETION_POLL_INTERVAL_MS = 1000;

/** How a deletion ended. `deleted` also covers a 404 (the party is gone). */
export type DeletionOutcome =
    | { kind: 'deleted' }
    | { kind: 'active' }
    | { kind: 'ended'; status: string }
    | { kind: 'timeout' }
    | { kind: 'error' };

interface DeletionPollingOptions {
    /** Status checks made before giving up while the party is still DeletionPending. */
    maxAttempts: number;
    /** Wait before the first check, to let the delete saga start. Default 0. */
    initialDelayMs?: number;
    /** The page-specific follow-up, called once after the outcome toast has been shown. */
    onSettled: (outcome: DeletionOutcome) => void;
}

interface PollResult {
    status: string;
    attempt: number;
}

function isNotFound(err: unknown): boolean {
    return !!err && typeof err === 'object'
        && (err as { response?: { status?: number } }).response?.status === 404;
}

type ToastType = 'success' | 'error' | 'info';
interface Settled {
    outcome: DeletionOutcome;
    toast: [string, ToastType];
    error?: unknown;
}

/** The outcome once the poll has one, or null while it should keep going. */
function settledFrom(result: PollResult | undefined, error: unknown, maxAttempts: number): Settled | null {
    if (error) {
        return { outcome: { kind: 'error' }, toast: ['Error checking deletion status', 'error'], error };
    }
    if (!result) return null;
    switch (result.status) {
        case 'Deleted':
            return { outcome: { kind: 'deleted' }, toast: ['Party deleted successfully', 'success'] };
        case 'Active':
            return { outcome: { kind: 'active' }, toast: ['Deletion failed: Party has active linked customers.', 'error'] };
        case 'DeletionPending':
            return result.attempt >= maxAttempts
                ? { outcome: { kind: 'timeout' }, toast: ['Deletion operation timed out. Please check status manually.', 'info'] }
                : null;
        default:
            return {
                outcome: { kind: 'ended', status: result.status },
                toast: [`Deletion ended with status: ${result.status}`, 'info'],
            };
    }
}

/**
 * Polls a party's status after its delete was accepted until the saga settles, shows the outcome
 * toast and then calls `onSettled`. Built on TanStack Query's `refetchInterval` (as `useSagaStatus`
 * is): polling stops when the outcome is known, when the page unmounts (nothing is shown or called
 * afterwards), or after `maxAttempts` checks.
 */
export function useDeletionPolling({ maxAttempts, initialDelayMs = 0, onSettled }: DeletionPollingOptions) {
    const { showToast } = useNotification();
    // `run` is part of the query key so a second delete of the same party starts a fresh query.
    const [state, setState] = useState<{ id: string; run: number; ready: boolean } | null>(null);
    const attempts = useRef(0);
    const id = state?.id ?? null;
    const run = state?.run ?? 0;
    const ready = state?.ready ?? false;

    const start = useCallback((partyId: string) => {
        attempts.current = 0;
        setState((prev) => ({ id: partyId, run: (prev?.run ?? 0) + 1, ready: initialDelayMs <= 0 }));
    }, [initialDelayMs]);

    useEffect(() => {
        if (id === null || ready) return;
        const timer = setTimeout(() => setState({ id, run, ready: true }), initialDelayMs);
        return () => clearTimeout(timer);
    }, [id, run, ready, initialDelayMs]);

    const query = useQuery<PollResult>({
        queryKey: ['partyDeletion', id, run],
        queryFn: async () => {
            attempts.current += 1;
            try {
                const response = await apiClient.get(`/api/parties/${id}`);
                return { status: response.data.status as string, attempt: attempts.current };
            } catch (err) {
                // 404 means the party is gone, i.e. deleted
                if (isNotFound(err)) return { status: 'Deleted', attempt: attempts.current };
                throw err;
            }
        },
        enabled: id !== null && ready,
        retry: false,
        gcTime: 0,
        refetchOnWindowFocus: false,
        refetchOnReconnect: false,
        refetchInterval: (q) =>
            q.state.data?.status === 'DeletionPending' && attempts.current < maxAttempts
                ? DELETION_POLL_INTERVAL_MS
                : false,
    });

    const result = useMemo(
        () => (id === null ? null : settledFrom(query.data, query.error, maxAttempts)),
        [id, query.data, query.error, maxAttempts],
    );

    const finish = useEffectEvent((s: Settled) => {
        if (s.error) console.error('Error checking status', s.error);
        showToast(...s.toast);
        onSettled(s.outcome);
    });
    useEffect(() => {
        if (result) finish(result);
    }, [result]);

    return { start, deletingId: id !== null && result === null ? id : null };
}
