import { useCallback, useEffect, useRef, useSyncExternalStore } from 'react';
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
let activePolls: ReadonlySet<string> = new Set();
const pollListeners = new Set<() => void>();

/** Records that a party's poll started or ended and tells every mounted hook to re-render. */
function setPolling(partyId: string, polling: boolean) {
    if (activePolls.has(partyId) === polling) return;
    // Immutable snapshot: a new Set per change, so useSyncExternalStore sees a new reference only then.
    const next = new Set(activePolls);
    if (polling) next.add(partyId);
    else next.delete(partyId);
    activePolls = next;
    pollListeners.forEach((listener) => listener());
}

/**
 * Test-only: forgets every registered poll. The registry is module-level state that outlives a test,
 * so a test that fails mid-poll would otherwise leave its party registered and break later tests.
 * Call it from `afterEach` in every test file that starts a deletion poll.
 */
export function __resetDeletionPollsForTests() {
    if (activePolls.size === 0) return;
    activePolls = new Set();
    // Notify so a still-mounted hook drops its stale snapshot instead of keeping it until the next change.
    pollListeners.forEach((listener) => listener());
}

function subscribePolls(listener: () => void) {
    pollListeners.add(listener);
    return () => { pollListeners.delete(listener); };
}
const pollsSnapshot = () => activePolls;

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
 * party again while its poll runs is ignored; `isPolling(id)` tells a page (also one mounted later)
 * that the party's deletion is still in flight.
 */
export function useDeletionPolling({ maxAttempts, initialDelayMs = 0, onOutcome, onSettled }: DeletionPollingOptions) {
    const { showToast } = useNotification();
    // Re-renders when any party's poll starts or ends, so `isPolling` is current even after a remount.
    const polls = useSyncExternalStore(subscribePolls, pollsSnapshot);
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
        setPolling(partyId, true);
        // The toast function comes from the app-level provider, so it stays valid after unmount.
        const { showToast: toast, onOutcome: outcomeHandler } = latest.current;
        void pollDeletion(partyId, maxAttempts, initialDelayMs).then((s) => {
            setPolling(partyId, false);
            if (s.error) console.error('Error checking status', s.error);
            toast(...s.toast);
            outcomeHandler?.(s.outcome);
            if (mounted.current) {
                latest.current.onSettled?.(s.outcome);
            }
        });
    }, [maxAttempts, initialDelayMs]);

    /** Whether a poll for this party is running anywhere in the app, including one started before this page mounted. */
    // Keyed on the immutable snapshot: stable while no poll starts or ends, but a new identity when one
    // does, so memoised consumers (e.g. table columns) that depend on it re-render their rows.
    const isPolling = useCallback((partyId: string) => polls.has(partyId), [polls]);

    return { start, isPolling };
}
