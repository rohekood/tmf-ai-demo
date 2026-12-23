import { useEffect, useRef } from 'react';
import {
    clearAllQualifiedServices,
    clearCartId,
    getCartOwner,
    setCartOwner,
} from '../features/ordering/storage';

/** Hex SHA-256 of the user id, or undefined when crypto.subtle is unavailable (non-secure context) or fails. */
async function hashUser(userId: string): Promise<string | undefined> {
    try {
        const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(userId));
        return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, '0')).join('');
    } catch {
        return undefined;
    }
}

/**
 * Keep per-user checkout state from leaking between users of the same browser.
 * - Session ends (authenticated -> unauthenticated, by expiry, a failed silent refresh or another tab, not
 *   only the logout button): clear the remembered qualified addresses. The cart id and the owner marker stay,
 *   so the same user signing in again finds their basket.
 * - Becoming authenticated with a user id (a first login, a re-login or a reload) compares a SHA-256 hash of
 *   the user id with the owner marker stored next to the cart id (the raw id is never stored):
 *   - a different owner: clear the cart id and the qualified addresses, then record the new user as owner
 *     (so A -> logout -> B and a reload as B both drop A's cart);
 *   - no owner (an anonymous cart): the user claims it; nothing is cleared;
 *   - the same owner: nothing happens.
 *   The hash is async, so a result for a superseded state is discarded.
 * - Without crypto.subtle (a non-secure context) the owner cannot be verified, so fail safe: clear the cart
 *   id and the qualified addresses and store no marker.
 * - An authenticated user without an id is not compared and does not claim the cart; it is never a user switch.
 * Nothing happens while Auth0 is still loading, nor for an anonymous visitor who never authenticated.
 */
export function useSessionCleanup(isAuthenticated: boolean, isLoading: boolean, userId: string | undefined): void {
    const wasAuthenticated = useRef(false);
    useEffect(() => {
        if (isLoading) return;
        if (!isAuthenticated) {
            if (wasAuthenticated.current) clearAllQualifiedServices();
            wasAuthenticated.current = false;
            return;
        }
        wasAuthenticated.current = true;
        if (userId === undefined) return;
        let cancelled = false;
        void hashUser(userId).then((owner) => {
            if (cancelled) return;
            if (owner === undefined) {
                clearAllQualifiedServices();
                clearCartId();
                return;
            }
            const stored = getCartOwner();
            if (stored !== undefined && stored !== owner) {
                clearAllQualifiedServices();
                clearCartId();
            }
            if (stored !== owner) setCartOwner(owner);
        });
        return () => {
            cancelled = true;
        };
    }, [isAuthenticated, isLoading, userId]);
}
