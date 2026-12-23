import { useEffect, useLayoutEffect, useState } from "react";
import {
    configureAuthBridge,
    holdRequestsUntilAuthReady,
    markAuthReady,
    noteAuthState,
    setAuthToken,
} from "../../api/client";
import { useAuth } from "../../auth/context";

/**
 * Bridges the identity provider to the API client: keeps the bearer token in
 * sync, releases the readiness gate (requests wait in the client until the
 * token is known) and tells the client how to refresh and re-login on a 401.
 */
export const AuthTokenSync = () => {
    const { getAccessTokenSilently, isAuthenticated, isLoading, loginWithRedirect } = useAuth();

    // The authentication state the token was last synced for. When the session turns
    // authenticated (in-page login) we hold requests in a layout effect, not in the
    // passive effect below: layout effects of the whole tree run in the commit, before
    // any passive effect (where components fire their requests), so no request can leave
    // without the token. It is an effect, not render code, on purpose: it only runs for
    // a committed render, so a discarded one (StrictMode double render, a suspended
    // transition) never changes the client's module state, and every hold has an effect
    // below that releases it. holdRequestsUntilAuthReady is idempotent.
    //
    // The hold-before-request guarantee also relies on tree order: layout effects run in
    // tree order, so AuthTokenSync must render before any subtree that fires requests
    // (main.tsx mounts it first, before the providers and the router). StrictMode's
    // dev-only layout-effect double invoke (mount, unmount, mount) is harmless: the hold
    // is idempotent and the effect has no cleanup.
    //
    // A change of the (settled) authentication state starts a new session: if the previous
    // one timed out waiting for the identity provider, forget that first (noteAuthState),
    // so the hold is a fresh one and not a no-op.
    const [syncedFor, setSyncedFor] = useState<boolean | null>(null);
    useLayoutEffect(() => {
        if (isLoading) return;
        noteAuthState(isAuthenticated);
        if (isAuthenticated && syncedFor !== true) holdRequestsUntilAuthReady();
    }, [isLoading, isAuthenticated, syncedFor]);

    useEffect(() => {
        configureAuthBridge({
            getAccessToken: (forceRefresh) =>
                getAccessTokenSilently(forceRefresh ? { cacheMode: "off" } : undefined),
            login: (returnTo) => loginWithRedirect({ appState: { returnTo } }),
        });
        return () => configureAuthBridge(null);
    }, [getAccessTokenSilently, loginWithRedirect]);

    useEffect(() => {
        // Still resolving the session (e.g. handling the login callback): keep holding.
        if (isLoading) return;
        let cancelled = false;
        const getToken = async () => {
            if (isAuthenticated) {
                holdRequestsUntilAuthReady();
                try {
                    const token = await getAccessTokenSilently();
                    if (!cancelled) setAuthToken(token);
                } catch (error) {
                    console.error("Error getting auth token", error);
                    if (!cancelled) setAuthToken(null);
                }
            } else {
                setAuthToken(null);
            }
            if (!cancelled) {
                setSyncedFor(isAuthenticated);
                markAuthReady();
            }
        };
        void getToken();
        return () => {
            cancelled = true;
        };
    }, [getAccessTokenSilently, isAuthenticated, isLoading]);

    return null;
};
