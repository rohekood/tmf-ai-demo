/** `card` fills a list card, `page` a detail/edit page, `bare` has no card chrome (route/auth-gate loaders). */
export type StateVariant = 'card' | 'page' | 'bare';

export const SPINNER_SIZE: Record<StateVariant, number> = { card: 24, page: 32, bare: 32 };

export function stateClassName(kind: 'loading' | 'error', variant: StateVariant): string {
    const chrome = variant === 'bare' ? [] : ['card'];
    return [...chrome, 'state', `state-${kind}`, `state-${variant}`].join(' ');
}

/** A load error; `response.status` is present on Axios errors. */
export interface LoadError {
    message: string;
    response?: { status?: number };
}

/**
 * True when there is nothing to report as a failure: no error, or an HTTP 404 (unless
 * `mapNotFound` is false, as for list endpoints, where a 404 is a real failure).
 */
export function isNotFound(error?: LoadError | null, mapNotFound = true): boolean {
    return !error || (mapNotFound && error.response?.status === 404);
}

/** "Failed to load <subject>: <reason>"; no error or an HTTP 404 reads "<Subject> not found". */
export function errorMessage(subject: string, error?: LoadError | null, mapNotFound = true): string {
    if (!isNotFound(error, mapNotFound)) return `Failed to load ${subject}: ${error?.message}`;
    return `${subject.charAt(0).toUpperCase()}${subject.slice(1)} not found`;
}
