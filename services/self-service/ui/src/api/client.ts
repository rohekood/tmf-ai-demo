import axios, { type InternalAxiosRequestConfig } from 'axios';
import { getRuntimeConfig } from '../config/runtime';

// The API origin (API_URL); empty = same origin, proxied to the BFF by nginx.
const baseURL = getRuntimeConfig().apiUrl || '';

let authToken: string | null = null;

export const setAuthToken = (token: string | null) => {
    authToken = token;
};

/**
 * Provider-agnostic hooks the API client needs from whatever identity provider
 * is in use (Auth0 today). Registered by AuthTokenSync; kept out of this module
 * so the client has no dependency on a specific SDK.
 */
export type AuthBridge = {
    /** Resolve a fresh access token; `forceRefresh` must bypass any cache. */
    getAccessToken: (forceRefresh: boolean) => Promise<string>;
    /** Start the interactive login, restoring `returnTo` afterwards. */
    login: (returnTo: string) => Promise<void>;
};

let bridge: AuthBridge | null = null;

export const configureAuthBridge = (next: AuthBridge | null) => {
    bridge = next;
};

// ---- Token readiness gate -------------------------------------------------
// While held, every request waits so nothing goes out before the token is
// known. With no gate (tests, or before main.tsx holds it) requests flow freely.
type Gate = { promise: Promise<void>; release: () => void; timer: ReturnType<typeof setTimeout> };
let gate: Gate | null = null;

// If the identity provider never settles (hung SDK, stuck token call) the gate
// opens anyway so public pages that call the API do not hang; requests then go
// out unauthenticated (a protected one gets a 401 and the 401 handling applies).
export const AUTH_READY_TIMEOUT_MS = 15_000;

// Set when the timeout above opened the gate while the session was still
// unresolved. While set, holdRequestsUntilAuthReady is a no-op: AuthTokenSync
// calls it from a layout effect that re-runs, so without this it would
// re-hold requests for another full timeout. Cleared by markAuthReady, i.e. when
// the identity provider finally settles (late token or anonymous), or by
// resetAuthTimeout when the authentication state changes (a new session then
// gets a fresh hold instead of inheriting the previous session's timeout).
let timedOut = false;

// Set at the timeout and cleared only by markAuthReady. Requests sent while it
// is set went out without a token and may have failed with a 401 the client
// cannot recover from (it only refreshes requests that carried a token), so
// when the identity provider finally settles the listener below is told to
// refetch. Separate from timedOut because resetAuthTimeout must not forget it.
let sentUnauthenticated = false;

let lateAuthReadyListener: (() => void) | null = null;

/** Register what to do when auth settles after a timeout (main.tsx: refetch all queries). */
export const onLateAuthReady = (listener: (() => void) | null) => {
    lateAuthReadyListener = listener;
};

// The settled authentication state last passed to noteAuthState.
let lastAuthState: boolean | null = null;

/**
 * Forget a previous timeout so the next hold is a full, fresh one. Also forgets
 * the state noteAuthState last saw, so the next call counts as a transition.
 */
export const resetAuthTimeout = () => {
    timedOut = false;
    lastAuthState = null;
};

/**
 * Report the settled authentication state. A change of it starts a new session,
 * which forgets a previous session's timeout. Idempotent per state. It writes module
 * state, so call it from a committed effect, never from render (a discarded render
 * would otherwise leave the state set with nothing committed to act on it).
 */
export const noteAuthState = (authenticated: boolean) => {
    if (lastAuthState === authenticated) return;
    lastAuthState = authenticated;
    timedOut = false;
};

const openGate = () => {
    if (!gate) return;
    clearTimeout(gate.timer);
    gate.release();
    gate = null;
};

export const markAuthReady = () => {
    timedOut = false;
    openGate();
    if (sentUnauthenticated) {
        sentUnauthenticated = false;
        lateAuthReadyListener?.();
    }
};

export const holdRequestsUntilAuthReady = () => {
    if (gate || timedOut) return;
    let release!: () => void;
    const promise = new Promise<void>((resolve) => {
        release = resolve;
    });
    const timer = setTimeout(() => {
        console.error(`Auth not ready after ${AUTH_READY_TIMEOUT_MS} ms; sending requests unauthenticated.`);
        timedOut = true;
        sentUnauthenticated = true;
        openGate();
    }, AUTH_READY_TIMEOUT_MS);
    gate = { promise, release, timer };
};

// ---- 401 handling -----------------------------------------------------------
// The cooldown below lives in sessionStorage so it survives the login round trip. If sessionStorage is
// unusable (throws) there is no way to remember a redirect across page loads, so a persistently rejected
// token could loop login -> 401 -> login. In that case we never auto-redirect: the 401 is surfaced to the
// caller as an error instead (the same outcome as before storage failures were handled, minus the throw).
const LOGIN_REDIRECT_KEY = 'auth.401-login-redirect-at';
// A login redirect that already happened this recently and still ended in a
// 401 means the backend rejects the token: stop instead of looping.
const LOGIN_REDIRECT_COOLDOWN_MS = 30_000;

let refreshing: Promise<void> | null = null;

const refreshToken = () => {
    refreshing ??= (async () => {
        try {
            setAuthToken(await bridge!.getAccessToken(true));
        } finally {
            refreshing = null;
        }
    })();
    return refreshing;
};

const redirectToLogin = async () => {
    setAuthToken(null);
    let last: number;
    try {
        last = Number(window.sessionStorage.getItem(LOGIN_REDIRECT_KEY) ?? 0);
        if (Date.now() - last >= LOGIN_REDIRECT_COOLDOWN_MS) {
            window.sessionStorage.setItem(LOGIN_REDIRECT_KEY, String(Date.now()));
        }
    } catch {
        console.error('Unauthorized and sessionStorage is unavailable; not redirecting to login (cannot throttle).');
        return;
    }
    if (Date.now() - last < LOGIN_REDIRECT_COOLDOWN_MS) {
        console.error('Unauthorized after re-login; not redirecting again.');
        return;
    }
    const { pathname, search, hash } = window.location;
    await bridge!.login(pathname + search + hash);
};

type RetriableConfig = InternalAxiosRequestConfig & { _authRetried?: boolean; _rateLimitRetried?: boolean };

// ---- 429 handling -----------------------------------------------------------
// The BFF (and any proxy in front of it) answers 429 with Retry-After when a caller exceeds its
// rate limit. GET and HEAD are safe to repeat whoever sent the 429. For POST, PUT, PATCH and DELETE
// retry only when the body code is RATE_LIMITED, which only the BFF limiter sends, before the
// request is processed; a 429 from anything else (a proxy or an upstream) may have been forwarded
// and acted on, and repeating it could do the work twice. Wait the advertised time and retry once,
// as long as the wait is short enough to feel like a slow response; a longer wait, or a second 429,
// reaches the caller as the usual request error.
export const MAX_RATE_LIMIT_WAIT_MS = 5_000;

const isRetrySafe = (method: string | undefined, data: unknown): boolean => {
    const m = (method ?? 'get').toUpperCase();
    if (m === 'GET' || m === 'HEAD') return true;
    return typeof data === 'object' && data !== null && (data as { code?: unknown }).code === 'RATE_LIMITED';
};

const retryAfterMs = (headers: unknown): number | null => {
    const raw = (headers as Record<string, unknown> | undefined)?.['retry-after'];
    const seconds = typeof raw === 'string' || typeof raw === 'number' ? Number(raw) : NaN;
    return Number.isFinite(seconds) && seconds >= 0 ? seconds * 1000 : null;
};

export const apiClient = axios.create({
    baseURL: baseURL,
    withCredentials: true, // Send cookies for Auth (if needed along with headers)
    headers: {
        'Content-Type': 'application/json',
    },
});

apiClient.interceptors.request.use(
    async (config) => {
        await gate?.promise;
        if (authToken) {
            config.headers.Authorization = `Bearer ${authToken}`;
        }
        return config;
    },
    (error) => Promise.reject(error)
);

// Response interceptor: on 429 with a short Retry-After wait and retry once; on 401 for an authenticated request, refresh the token
// once and retry; if that fails (or the retry is 401 again) go to login once.
apiClient.interceptors.response.use(
    (response) => response,
    async (error) => {
        const config: RetriableConfig | undefined = error.config;
        if (error.response?.status === 429 && config && !config._rateLimitRetried) {
            const waitMs = retryAfterMs(error.response.headers);
            if (waitMs !== null && waitMs <= MAX_RATE_LIMIT_WAIT_MS && isRetrySafe(config.method, error.response.data)) {
                config._rateLimitRetried = true;
                await new Promise((resolve) => setTimeout(resolve, waitMs));
                return apiClient.request(config);
            }
        }
        if (error.response?.status !== 401 || !bridge || !config?.headers?.Authorization) {
            throw error;
        }
        if (config._authRetried) {
            await redirectToLogin();
            throw error;
        }
        config._authRetried = true;
        try {
            await refreshToken();
        } catch {
            await redirectToLogin();
            throw error;
        }
        return apiClient.request(config);
    }
);
