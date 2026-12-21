import { useEffect, useState } from "react";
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
    // authenticated (in-page login) we hold requests during render, synchronously with
    // the state change, instead of waiting for the effect below: passive effects can run
    // after a request already left without the token. holdRequestsUntilAuthReady is
    // idempotent, so repeated or discarded renders are harmless.
    //
    // A change of the (settled) authentication state starts a new session: if the previous
    // one timed out waiting for the identity provider, forget that first, so the hold
    // below is a fresh one and not a no-op. Keyed on the state the client last saw
    // (not setState, which re-renders and doubled the holds, and not a ref, which
    // react-hooks/refs forbids writing in render), so a repeated or discarded
    // render sees the same state and does nothing more.
    const [syncedFor, setSyncedFor] = useState<boolean | null>(null);
    if (!isLoading) noteAuthState(isAuthenticated);
    if (!isLoading && isAuthenticated && syncedFor !== true) holdRequestsUntilAuthReady();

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
