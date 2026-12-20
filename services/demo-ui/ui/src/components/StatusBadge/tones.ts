export type BadgeTone = 'neutral' | 'primary' | 'info' | 'success' | 'warning' | 'danger';

/**
 * Central status/type -> tone map. Keys are lowercase; lookup lowercases the
 * status once, so callers never need their own toLowerCase(). Anything not
 * listed renders with the neutral tone (or an explicit `tone`).
 */
export const STATUS_TONES: Readonly<Record<string, BadgeTone>> = {
    // lifecycle / record status
    draft: 'neutral',
    inactive: 'neutral',
    unknown: 'neutral',
    initialized: 'warning',
    prospecting: 'warning',
    suspended: 'warning',
    active: 'success',
    validated: 'success',
    retired: 'danger',
    deleted: 'danger',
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
