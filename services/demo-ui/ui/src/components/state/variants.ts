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

/** True for an HTTP 401: the request carried no valid session (the client already tried to refresh or re-login). */
export function isUnauthorized(error?: LoadError | null): boolean {
    return error?.response?.status === 401;
}

/**
 * User-facing text for a failed load, by class of failure. The technical reason (the raw Axios
 * message, status code or URL) is never part of the text.
 */
function failureText(subject: string, error: LoadError, canSignIn: boolean): string {
    const status = error.response?.status;
    if (error.code && TIMEOUT_CODES.has(error.code)) return `Loading ${subject} took too long. Please try again.`;
    if (isNetworkError(error)) return `Could not load ${subject}. Check your internet connection and try again.`;
    if (status === 401) {
        return canSignIn
            ? `You are not signed in, or your session has expired. Please sign in again to view ${subject}.`
            // No Sign in button is offered (e.g. auth is disabled): do not tell the user to do something they cannot.
            : `You are not signed in, or your session has expired, so ${subject} could not be loaded. Reload the page or contact an administrator.`;
    }
    if (status === 403) return `You are not allowed to view ${subject}.`;
    if (status === 404) return `Could not load ${subject}. The requested data was not found.`;
    if (status !== undefined && status >= 500) return `Could not load ${subject} because of a server problem. Please try again in a moment.`;
    return `Could not load ${subject}. Please try again.`;
}

/**
 * Friendly text for a failed action (a delete, a checkout), by class of failure; `action` is a
 * verb phrase such as "delete the party". Like `failureText`, never shows the raw Axios message.
 */
export function actionErrorMessage(action: string, error?: LoadError | null): string {
    const status = error?.response?.status;
    if (error?.code && TIMEOUT_CODES.has(error.code)) return `Could not ${action}: the request took too long. Please try again.`;
    if (error && isNetworkError(error)) return `Could not ${action}. Check your internet connection and try again.`;
    if (status === 401) return `Could not ${action}: you are not signed in, or your session has expired. Sign in and try again.`;
    if (status === 403) return `You are not allowed to ${action}.`;
    if (status === 404) return `Could not ${action}. The item was not found.`;
    if (status !== undefined && status >= 500) return `Could not ${action} because of a server problem. Please try again in a moment.`;
    return `Could not ${action}. Please try again.`;
}

/**
 * Friendly text for a failed load (see `failureText`); no error or an HTTP 404 reads "<Subject> not found".
 * `canSignIn` (default true) is whether a "Sign in" button accompanies a 401; when false the 401 text
 * does not ask the user to sign in.
 */
export function errorMessage(subject: string, error?: LoadError | null, mapNotFound = true, canSignIn = true): string {
    if (error && !isNotFound(error, mapNotFound)) return failureText(subject, error, canSignIn);
    return `${subject.charAt(0).toUpperCase()}${subject.slice(1)} not found`;
}
