export type BadgeTone = 'neutral' | 'primary' | 'info' | 'success' | 'warning' | 'danger';

/**
 * Central status/type -> tone map. Keys are lowercase; lookup lowercases the
 * status once, so callers never need their own toLowerCase(). Anything not
 * listed renders with the neutral tone (or an explicit `tone`).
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
    // party deletion saga ("deletion pending" variants cover display labels)
    deletionpending: 'warning',
    'deletion pending': 'warning',
    deletion_pending: 'warning',
    'deletion-pending': 'warning',
    // order / saga / outbox processing states (upper-case in the backends)
    new: 'info',
    pending: 'warning',
    in_progress: 'info',
    'in progress': 'info',
    inprogress: 'info',
    in_flight: 'info',
    inventory_reserved: 'info',
    compensating: 'warning',
    published: 'success',
    paid: 'success',
    completed: 'success',
    failed: 'danger',
    cancelled: 'danger',
    canceled: 'danger',
    // qualification result
    qualified: 'success',
    unqualified: 'neutral',
    error: 'danger',
    // party type
    individual: 'primary',
    organization: 'info',
    // debug message type
    command: 'info',
    event: 'warning',
    query: 'success',
};

export function toneFor(status: string): BadgeTone {
    return STATUS_TONES[status.toLowerCase()] ?? 'neutral';
}
