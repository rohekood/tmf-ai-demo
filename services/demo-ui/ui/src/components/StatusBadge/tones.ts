export type BadgeTone = 'neutral' | 'primary' | 'info' | 'success' | 'warning' | 'danger';

/**
 * Central status/type -> tone map. Keys are normalised (see normaliseStatus):
 * lowercase with spaces, underscores and hyphens removed, so 'IN_PROGRESS',
 * 'In-Progress' and 'in progress' all use the key `inprogress`, so callers never
 * need their own toLowerCase(). Anything not listed renders with the neutral tone
 * (or an explicit `tone`).
 */
export const STATUS_TONES: Readonly<Record<string, BadgeTone>> = {
    // lifecycle / record status
    draft: 'neutral',
    // 'inactive' is neutral, not danger: it is a deliberate off state (like draft),
    // not a failure; the party list and party detail agree on it.
    inactive: 'neutral',
    unknown: 'neutral',
    initialized: 'warning',
    prospecting: 'warning',
    suspended: 'warning',
    active: 'success',
    validated: 'success',
    retired: 'danger',
    deleted: 'danger',
    // lifecycle statuses of the catalog, cart and customer services
    created: 'neutral',
    closed: 'neutral',
    pricing: 'info',
    obsolete: 'danger',
    // party deletion saga
    deletionpending: 'warning',
    // order / saga / outbox processing states (upper-case in the backends)
    new: 'info',
    pending: 'warning',
    inprogress: 'info',
    inflight: 'info',
    inventoryreserved: 'info',
    // PAYMENT_AUTHORIZED is mid-saga (the tracker shows the order step as current);
    // PAYMENT_FAILED is a terminal failure, like failed.
    paymentauthorized: 'info',
    paymentfailed: 'danger',
    compensating: 'warning',
    published: 'success',
    paid: 'success',
    completed: 'success',
    failed: 'danger',
    // TIMED_OUT: the saga monitor gave up on a saga that waited too long for a reply.
    timedout: 'danger',
    // DEAD is the outbox's terminal state after the retry cap: a failure, like failed.
    dead: 'danger',
    cancelled: 'danger',
    canceled: 'danger',
    // qualification result: 'unqualified' is warning, not neutral: the user must act on it
    // (the address is not serviceable), unlike the inert neutral states.
    qualified: 'success',
    unqualified: 'warning',
    error: 'danger',
    // party type
    individual: 'primary',
    organization: 'info',
    // debug message type
    command: 'info',
    event: 'warning',
    query: 'success',
};

export function normaliseStatus(status: string): string {
    return status.toLowerCase().replace(/[\s_-]+/g, '');
}

export function toneFor(status: string): BadgeTone {
    return STATUS_TONES[normaliseStatus(status)] ?? 'neutral';
}
