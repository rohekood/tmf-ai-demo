import axios, { type InternalAxiosRequestConfig } from 'axios';
import { getRuntimeConfig } from '../config/runtime';

// The BFF URL.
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
type Gate = { promise: Promise<void>; release: () => void };
let gate: Gate | null = null;

export const holdRequestsUntilAuthReady = () => {
    if (gate) return;
    let release!: () => void;
    const promise = new Promise<void>((resolve) => {
        release = resolve;
    });
    gate = { promise, release };
};

export const markAuthReady = () => {
    gate?.release();
    gate = null;
};

// ---- 401 handling -----------------------------------------------------------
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
    const last = Number(window.sessionStorage.getItem(LOGIN_REDIRECT_KEY) ?? 0);
    if (Date.now() - last < LOGIN_REDIRECT_COOLDOWN_MS) {
        console.error('Unauthorized after re-login; not redirecting again.');
        return;
    }
    window.sessionStorage.setItem(LOGIN_REDIRECT_KEY, String(Date.now()));
    const { pathname, search, hash } = window.location;
    await bridge!.login(pathname + search + hash);
};

type RetriableConfig = InternalAxiosRequestConfig & { _authRetried?: boolean };

export const apiClient = axios.create({
    baseURL: baseURL,
    withCredentials: true, // Send cookies for Auth (if needed along with headers)
    headers: {
        'Content-Type': 'application/json',
    },
});

apiClient.interceptors.request.use(
    async (config) => {
        if (typeof config.url === 'string' && config.url.startsWith('/api/api/')) {
            config.url = config.url.replace('/api/api/', '/api/');
        }
        await gate?.promise;
        if (authToken) {
            config.headers.Authorization = `Bearer ${authToken}`;
        }
        return config;
    },
    (error) => Promise.reject(error)
);

// Response interceptor: on 401 for an authenticated request, refresh the token
// once and retry; if that fails (or the retry is 401 again) go to login once.
apiClient.interceptors.response.use(
    (response) => response,
    async (error) => {
        const config: RetriableConfig | undefined = error.config;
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
