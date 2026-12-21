export type StateVariant = 'card' | 'page';

export const SPINNER_SIZE: Record<StateVariant, number> = { card: 24, page: 32 };

export function stateClassName(kind: 'loading' | 'error', variant: StateVariant): string {
    return ['card', 'state', `state-${kind}`, `state-${variant}`].join(' ');
}

/** A load error; `response.status` is present on Axios errors. */
export interface LoadError {
    message: string;
    response?: { status?: number };
}

/** True when there is nothing to report as a failure: no error, or an HTTP 404. */
export function isNotFound(error?: LoadError | null): boolean {
    return !error || error.response?.status === 404;
}

/** "Failed to load <subject>: <reason>"; no error or an HTTP 404 reads "<Subject> not found". */
export function errorMessage(subject: string, error?: LoadError | null): string {
    if (!isNotFound(error)) return `Failed to load ${subject}: ${error?.message}`;
    return `${subject.charAt(0).toUpperCase()}${subject.slice(1)} not found`;
}
