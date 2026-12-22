import { useCallback, useEffect, useRef, useState } from 'react';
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
    /**
     * Runs once the outcome toast has been shown, even if the page was left in the meantime
     * (the poll is not tied to the page). For work that is valid anywhere, e.g. invalidating a list.
     */
    onOutcome?: (outcome: DeletionOutcome) => void;
    /** Like `onOutcome`, but only called while the page is still mounted (e.g. navigating). */
    onSettled?: (outcome: DeletionOutcome) => void;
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

/** The outcome of one status check, or null while the party is still DeletionPending. */
function settledFrom(status: string, attempt: number, maxAttempts: number): Settled | null {
    switch (status) {
        case 'Deleted':
            return { outcome: { kind: 'deleted' }, toast: ['Party deleted successfully', 'success'] };
        case 'Active':
            return { outcome: { kind: 'active' }, toast: ['Deletion failed: Party has active linked customers.', 'error'] };
        case 'DeletionPending':
            return attempt >= maxAttempts
                ? { outcome: { kind: 'timeout' }, toast: ['Deletion operation timed out. Please check status manually.', 'info'] }
                : null;
        default:
            return {
                outcome: { kind: 'ended', status },
                toast: [`Deletion ended with status: ${status}`, 'info'],
            };
    }
}

/** Party ids with a poll in flight, so starting the same party twice does not poll it twice. */
const activePolls = new Set<string>();

/** Whether a status check says the party is gone: the API answers 404 once it is deleted. */
async function checkStatus(partyId: string): Promise<string> {
    try {
        const response = await apiClient.get(`/api/parties/${partyId}`);
        return response.data.status as string;
    } catch (err) {
        if (isNotFound(err)) return 'Deleted';
        throw err;
    }
}

const sleep = (ms: number) => new Promise<void>((resolve) => setTimeout(resolve, ms));

/** Polls until the saga settles; resolves with the outcome. Never rejects. Not tied to React. */
async function pollDeletion(partyId: string, maxAttempts: number, initialDelayMs: number): Promise<Settled> {
    if (initialDelayMs > 0) await sleep(initialDelayMs);
    for (let attempt = 1; ; attempt++) {
        let settled: Settled | null;
        try {
            settled = settledFrom(await checkStatus(partyId), attempt, maxAttempts);
        } catch (error) {
            return { outcome: { kind: 'error' }, toast: ['Error checking deletion status', 'error'], error };
        }
        if (settled) return settled;
        await sleep(DELETION_POLL_INTERVAL_MS);
    }
}

/**
 * Polls a party's status after its delete was accepted until the saga settles, then shows the
 * outcome toast and calls `onOutcome` and `onSettled`. The poll belongs to the app, not the page:
 * if the user navigates away it keeps going, so the toast and `onOutcome` (e.g. refreshing the list)
 * still happen; `onSettled` (e.g. navigating) is skipped once the page is gone. Starting the same
 * party again while its poll runs is ignored.
 */
export function useDeletionPolling({ maxAttempts, initialDelayMs = 0, onOutcome, onSettled }: DeletionPollingOptions) {
    const { showToast } = useNotification();
    const [deletingId, setDeletingId] = useState<string | null>(null);
    const mounted = useRef(true);
    useEffect(() => {
        mounted.current = true;
        return () => { mounted.current = false; };
    }, []);
    // The callbacks are read when the poll settles, so they see the page's latest props and state.
    const latest = useRef({ showToast, onOutcome, onSettled });
    useEffect(() => { latest.current = { showToast, onOutcome, onSettled }; });

    const start = useCallback((partyId: string) => {
        if (activePolls.has(partyId)) return;
        activePolls.add(partyId);
        setDeletingId(partyId);
        // The toast function comes from the app-level provider, so it stays valid after unmount.
        const { showToast: toast, onOutcome: outcomeHandler } = latest.current;
        void pollDeletion(partyId, maxAttempts, initialDelayMs).then((s) => {
            activePolls.delete(partyId);
            if (s.error) console.error('Error checking status', s.error);
            toast(...s.toast);
            outcomeHandler?.(s.outcome);
            if (mounted.current) {
                setDeletingId((cur) => (cur === partyId ? null : cur));
                latest.current.onSettled?.(s.outcome);
            }
        });
    }, [maxAttempts, initialDelayMs]);

    return { start, deletingId };
}
