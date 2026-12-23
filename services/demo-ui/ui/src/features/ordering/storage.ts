import { safeSessionItem, type SafeSessionItem } from '../../lib/safeStorage';

/**
 * Centralized localStorage key for the active cart ID.
 * Import this constant in every component that reads or writes the cart ID
 * to guarantee all components use the same key.
 */
export const CART_ID_KEY = 'cartId';

const cartIdListeners = new Set<() => void>();

/**
 * localStorage can be unusable (Safari private mode, blocked third-party storage, quota exceeded): even
 * reading `window.localStorage` may throw. Never crash the page over it. When a read or write fails we
 * keep the id in this in-memory store, so the cart still works for the session (it is lost on reload).
 * `memoryOnly` is true while localStorage cannot be trusted as the source of truth (a write or remove
 * failed); a later successful write hands authority back to localStorage.
 *
 * Accepted edge cases (deliberately not "fixed": the fallback only exists for unusable storage, where a
 * second tab cannot share a cart anyway; both are pinned by tests in storage.unavailable.test.tsx):
 * - While `memoryOnly`, a `storage` event from another tab still notifies subscribers (subscribeCartId
 *   cannot know the storage is untrusted), but getCartId keeps returning the in-memory id, so the
 *   re-render sees no change.
 * - After a successful write, `memoryOnly` is false and a later getItem that throws returns the memory
 *   id from our last write, which can be stale if another tab changed the stored id in between.
 */
let memoryCartId: string | undefined;
let memoryOnly = false;

/** The stored cart id, or undefined when no cart is active. */
export function getCartId(): string | undefined {
    if (memoryOnly) return memoryCartId;
    try {
        return localStorage.getItem(CART_ID_KEY) || undefined;
    } catch {
        return memoryCartId;
    }
}

/** Store the active cart id and notify same-tab subscribers (the `storage` event only fires in other tabs). */
export function setCartId(id: string): void {
    memoryCartId = id;
    try {
        localStorage.setItem(CART_ID_KEY, id);
        memoryOnly = false;
    } catch {
        memoryOnly = true;
    }
    cartIdListeners.forEach((notify) => notify());
}

/** Forget the active cart id and notify same-tab subscribers. */
export function clearCartId(): void {
    memoryCartId = undefined;
    try {
        localStorage.removeItem(CART_ID_KEY);
        memoryOnly = false;
    } catch {
        memoryOnly = true;
    }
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

/** The address a cart was qualified for and the services added from that qualification. */
export interface QualifiedService {
    address: { street: string; number: string; city: string; zip: string };
    services: string[];
}

const QUALIFIED_KEY_PREFIX = 'qualifiedService:';
const qualifiedItems = new Map<string, SafeSessionItem>();

function qualifiedItem(cartId: string): SafeSessionItem {
    let item = qualifiedItems.get(cartId);
    if (!item) {
        item = safeSessionItem(QUALIFIED_KEY_PREFIX + cartId);
        qualifiedItems.set(cartId, item);
    }
    return item;
}

/**
 * Remember, per cart and in this tab only (sessionStorage), the address the user qualified and the
 * service they added, so checkout can show them. The BFF links no cart to a qualification session, so
 * this is a frontend snapshot. Adding another service for the same address appends to the list; a
 * different address starts over (a cart is normally for one address).
 */
export function saveQualifiedService(cartId: string, address: QualifiedService['address'], service: string): void {
    const previous = getQualifiedService(cartId);
    const same = previous && JSON.stringify(previous.address) === JSON.stringify(address);
    const services = same && previous ? previous.services : [];
    if (!services.includes(service)) services.push(service);
    qualifiedItem(cartId).set(JSON.stringify({ address, services }));
}

/** The remembered address/services for a cart, or undefined when none (other tab, expired, malformed). */
export function getQualifiedService(cartId: string): QualifiedService | undefined {
    const raw = qualifiedItem(cartId).get();
    if (!raw) return undefined;
    try {
        const v = JSON.parse(raw) as Partial<QualifiedService> | null;
        const a = v?.address;
        if (!a || typeof a.street !== 'string' || typeof a.number !== 'string' || typeof a.city !== 'string' || typeof a.zip !== 'string') return undefined;
        if (!Array.isArray(v?.services) || !v.services.every((s) => typeof s === 'string')) return undefined;
        return { address: a, services: v.services };
    } catch {
        return undefined;
    }
}
