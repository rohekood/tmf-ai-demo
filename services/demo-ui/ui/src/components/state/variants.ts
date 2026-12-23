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
    /** Axios error code, e.g. `ERR_NETWORK` or `ECONNABORTED`. */
    code?: string;
    response?: { status?: number };
}

/**
 * True when there is nothing to report as a failure: no error, or an HTTP 404 (unless
 * `mapNotFound` is false, as for list endpoints, where a 404 is a real failure).
 */
export function isNotFound(error?: LoadError | null, mapNotFound = true): boolean {
    return !error || (mapNotFound && error.response?.status === 404);
}

const TIMEOUT_CODES = new Set(['ECONNABORTED', 'ETIMEDOUT']);

/** The browser could not reach the server at all: Axios sets no `response` and code ERR_NETWORK. */
function isNetworkError(error: LoadError): boolean {
    return !error.response && (error.code === 'ERR_NETWORK' || error.message === 'Network Error');
}

/**
 * User-facing text for a failed load, by class of failure. The technical reason (the raw Axios
 * message, status code or URL) is never part of the text.
 */
function failureText(subject: string, error: LoadError): string {
    const status = error.response?.status;
    if (error.code && TIMEOUT_CODES.has(error.code)) return `Loading ${subject} took too long. Please try again.`;
    if (isNetworkError(error)) return `Could not load ${subject}. Check your internet connection and try again.`;
    if (status === 401 || status === 403) return `You are not signed in or not allowed to view ${subject}. Try signing in again.`;
    if (status === 404) return `Could not load ${subject}. The requested data was not found.`;
    if (status !== undefined && status >= 500) return `Could not load ${subject} because of a server problem. Please try again in a moment.`;
    return `Could not load ${subject}. Please try again.`;
}

/** Friendly text for a failed load (see `failureText`); no error or an HTTP 404 reads "<Subject> not found". */
export function errorMessage(subject: string, error?: LoadError | null, mapNotFound = true): string {
    if (error && !isNotFound(error, mapNotFound)) return failureText(subject, error);
    return `${subject.charAt(0).toUpperCase()}${subject.slice(1)} not found`;
}
