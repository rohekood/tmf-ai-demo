/**
 * Centralized localStorage key for the active cart ID.
 * Import this constant in every component that reads or writes the cart ID
 * to guarantee all components use the same key.
 */
export const CART_ID_KEY = 'cartId';

const cartIdListeners = new Set<() => void>();

/** The stored cart id, or undefined when no cart is active. */
export function getCartId(): string | undefined {
    return localStorage.getItem(CART_ID_KEY) || undefined;
}

/** Store the active cart id and notify same-tab subscribers (the `storage` event only fires in other tabs). */
export function setCartId(id: string): void {
    localStorage.setItem(CART_ID_KEY, id);
    cartIdListeners.forEach((notify) => notify());
}

/** Forget the active cart id and notify same-tab subscribers. */
export function clearCartId(): void {
    localStorage.removeItem(CART_ID_KEY);
    cartIdListeners.forEach((notify) => notify());
}

/**
 * Subscribe to cart id changes: writes made through setCartId/clearCartId in this tab, and `storage`
 * events from other tabs (key === CART_ID_KEY, or null when another tab cleared all storage).
 * Returns the unsubscribe function.
 */
export function subscribeCartId(onChange: () => void): () => void {
    const onStorage = (e: StorageEvent) => {
        if (e.key === CART_ID_KEY || e.key === null) onChange();
    };
    cartIdListeners.add(onChange);
    window.addEventListener('storage', onStorage);
    return () => {
        cartIdListeners.delete(onChange);
        window.removeEventListener('storage', onStorage);
    };
}

/**
 * Session-storage key holding the address an anonymous user entered before being
 * sent to login when they tried to add an offering to the cart. After login we
 * restore it and re-run qualification so the user can resume with customer
 * pricing.
 */
export const QUALIFY_RESUME_KEY = 'qualifyResumeAddress';
