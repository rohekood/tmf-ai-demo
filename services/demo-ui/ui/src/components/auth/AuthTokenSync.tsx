import { useEffect } from "react";
import {
    configureAuthBridge,
    holdRequestsUntilAuthReady,
    markAuthReady,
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
            if (!cancelled) markAuthReady();
        };
        void getToken();
        return () => {
            cancelled = true;
        };
    }, [getAccessTokenSilently, isAuthenticated, isLoading]);

    return null;
};
