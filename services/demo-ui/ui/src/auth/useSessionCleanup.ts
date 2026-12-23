import { useEffect, useRef, useState } from 'react';
import {
    clearAllQualifiedServices,
    clearCartId,
    getCartId,
    getCartOwner,
    removeQualifiedService,
    setCartOwner,
} from '../features/ordering/storage';

/**
 * Owner marker for a cart whose owner could not be verified (the digest threw). It is not a hash, so it never
 * equals a real owner: the next verified user clears that cart instead of claiming it.
 */
const UNVERIFIED_OWNER = 'unverified';

/**
 * Hex SHA-256 of the user id, "unavailable" when crypto.subtle is missing (non-secure context), or "failed"
 * when crypto.subtle.digest throws in a secure context (possibly transient).
 */
async function hashUser(userId: string): Promise<string | 'unavailable' | 'failed'> {
    if (typeof crypto === 'undefined' || !crypto.subtle) return 'unavailable';
    try {
        const digest = await crypto.subtle.digest('SHA-256', new TextEncoder().encode(userId));
        return Array.from(new Uint8Array(digest), (b) => b.toString(16).padStart(2, '0')).join('');
    } catch {
        return 'failed';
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
 * - If the owner cannot be verified, fail safe, but tell the two causes apart:
 *   - "unavailable" (no crypto.subtle): clear the cart id and the qualified addresses and store no marker.
 *     Insecure origins never mount AuthBridge, so only the dev-only local login hits this in practice;
 *     `keepCartWhenUnverifiable` (one shared owner, no real users) keeps the cart instead.
 *   - "failed" (digest threw in a secure context, possibly transient): a transient failure must not cost a
 *     user their cart, so when no owner marker is stored (an anonymous cart) or the marker is already the
 *     "unverified" one, the cart is kept and stamped with the "unverified" marker. That marker never equals a real
 *     owner hash, so the next verified user (A or B) clears the cart instead of claiming it: a cart that was
 *     touched while its owner was unverifiable never reaches a different user. When a real owner marker is stored
 *     the cart belongs to someone, a user switch cannot be ruled out, so it is cleared right away.
 * - A verified different-owner clear is compare-and-clear: it removes the cart id only if it still equals the id
 *   read when the check started (otherwise only the stale cart's own snapshot goes), so a cart created inside the
 *   async window survives (it is stamped with the new owner's marker).
 * - An authenticated user without an id is not compared and does not claim the cart; it is never a user switch.
 * Nothing happens while Auth0 is still loading, nor for an anonymous visitor who never authenticated.
 *
 * Returns "owner verified": false from the first render in which a user id is authenticated until the
 * comparison (and any clear) for exactly that id has finished. The hash is async, so without this the cart
 * queries would fire with the previous user's cart id in that window. It is computed during render (not in an
 * effect) so no child fetches before it flips. Anonymous visitors, a missing id and Auth0 loading are ready.
 */
export function useSessionCleanup(
    isAuthenticated: boolean,
    isLoading: boolean,
    userId: string | undefined,
    options: { keepCartWhenUnverifiable?: boolean } = {},
): boolean {
    const wasAuthenticated = useRef(false);
    const [verifiedId, setVerifiedId] = useState<string | undefined>(undefined);
    // A verified id does not survive a logout: reset while rendering (React's derived-state pattern).
    if (!isLoading && !isAuthenticated && verifiedId !== undefined) setVerifiedId(undefined);
    const keepCart = options.keepCartWhenUnverifiable === true;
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
        // The cart id the check started with. The digest is async, so the clear is compare-and-clear: a cart
        // created inside the window (a different id) is not the stale one and must survive.
        const startCartId = getCartId();
        const clearStale = () => {
            if (getCartId() === startCartId) {
                clearAllQualifiedServices();
                clearCartId();
            } else if (startCartId !== undefined) {
                removeQualifiedService(startCartId);
            }
        };
        void hashUser(userId).then((owner) => {
            if (cancelled) return;
            if (owner === 'unavailable' || owner === 'failed') {
                // No owner hash. Unavailable: fail closed. Failed: keep a cart with no real owner, stamped
                // "unverified" so a later verified user clears it; clear a cart owned by a real hash.
                const current = getCartOwner();
                const keepUnverified = owner === 'failed' && (current === undefined || current === UNVERIFIED_OWNER);
                if (keepUnverified) setCartOwner(UNVERIFIED_OWNER);
                else if (!keepCart) {
                    clearAllQualifiedServices();
                    clearCartId();
                }
            } else {
                const stored = getCartOwner();
                if (stored !== undefined && stored !== owner) clearStale();
                if (stored !== owner) setCartOwner(owner);
            }
            setVerifiedId(userId);
        });
        return () => {
            cancelled = true;
        };
    }, [isAuthenticated, isLoading, userId, keepCart]);
    return isLoading || !isAuthenticated || userId === undefined || verifiedId === userId;
}
