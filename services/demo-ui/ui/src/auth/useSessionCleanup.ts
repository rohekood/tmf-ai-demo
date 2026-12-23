import { useEffect, useRef } from 'react';
import { clearAllQualifiedServices, clearCartId } from '../features/ordering/storage';

/**
 * Forget the per-user checkout state when the Auth0 session ends WITHOUT the logout button (token expiry,
 * a failed silent refresh, another tab logging out): only AuthBridge.logout clears otherwise.
 * - Authenticated -> unauthenticated: clear the remembered qualified addresses (personal data in this tab).
 * - Authenticated as user A -> authenticated as user B: also drop the cart id (localStorage), which belongs
 *   to A; B must not be pointed at A's cart.
 * The cart id is deliberately NOT cleared when the session merely ends: it is the user's own basket, the
 * BFF only serves it with their token, and the same user signing in again should find it.
 * Nothing happens before the first authenticated state (an anonymous visitor, or the login redirect), and
 * not while Auth0 is still loading.
 */
export function useSessionCleanup(isAuthenticated: boolean, isLoading: boolean, userId: string | undefined): void {
    const last = useRef<string | undefined>(undefined);
    useEffect(() => {
        if (isLoading) return;
        const current = isAuthenticated ? (userId ?? 'unknown') : undefined;
        const previous = last.current;
        last.current = current;
        if (previous === undefined || current === previous) return;
        clearAllQualifiedServices();
        if (current !== undefined) clearCartId();
    }, [isAuthenticated, isLoading, userId]);
}
