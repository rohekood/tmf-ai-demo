import { safeSessionItem, type SafeSessionItem } from '../../lib/safeStorage';

/**
 * Centralized localStorage key for the active cart ID.
 * Import this constant in every component that reads or writes the cart ID
 * to guarantee all components use the same key.
 */
export const CART_ID_KEY = 'cartId';

/**
 * localStorage key of the cart's owner marker: a SHA-256 hash of the signed-in user's `sub` (never the raw
 * sub), written next to the cart id. It survives logout on purpose, so the next different user is detected.
 */
export const CART_OWNER_KEY = 'cartOwner';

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

/** The stored cart owner hash, or undefined when the cart has no owner yet (or storage is unusable). */
export function getCartOwner(): string | undefined {
    try {
        return localStorage.getItem(CART_OWNER_KEY) || undefined;
    } catch {
        return undefined;
    }
}

/** Record who owns the cart (a hash, see CART_OWNER_KEY). Best effort: unusable storage means a memory-only cart anyway. */
export function setCartOwner(ownerHash: string): void {
    try {
        localStorage.setItem(CART_OWNER_KEY, ownerHash);
    } catch {
        // storage unusable: nothing persists, so there is no cart to mis-assign across reloads.
    }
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

export type QualifiedAddress = { street: string; number: string; city: string; zip: string };

/** What was qualified for one cart line (keyed by offering id): the address and the service name. */
export interface QualifiedLine {
    address: QualifiedAddress;
    service: string;
    /** The same offering was added for two different addresses: we cannot say which one the line is for. */
    ambiguous?: boolean;
}

/** One address and the services of the CURRENT cart lines that were qualified for it. */
export interface QualifiedGroup {
    address: QualifiedAddress;
    services: string[];
}

const QUALIFIED_KEY_PREFIX = 'qualifiedService:';
// One SafeSessionItem per cart touched in this page load. An entry is dropped when its record is removed
// (order completed) or when every record is cleared, so the map never outlives the records it fronts.
const qualifiedItems = new Map<string, SafeSessionItem>();
const qualifiedListeners = new Set<() => void>();

function notifyQualified(): void {
    qualifiedListeners.forEach((notify) => notify());
}

/**
 * Subscribe to changes of the remembered qualifications: writes made through this module in this tab, and
 * `storage` events (key under the qualifiedService: prefix, or null when storage was cleared). sessionStorage
 * is per tab so the event rarely fires, but listening costs nothing and keeps the view honest if it does.
 */
export function subscribeQualified(onChange: () => void): () => void {
    const onStorage = (e: StorageEvent) => {
        if (e.key === null || e.key.startsWith(QUALIFIED_KEY_PREFIX)) onChange();
    };
    qualifiedListeners.add(onChange);
    window.addEventListener('storage', onStorage);
    return () => {
        qualifiedListeners.delete(onChange);
        window.removeEventListener('storage', onStorage);
    };
}

/**
 * The raw stored record of a cart (a stable string for useSyncExternalStore), null when none. Reading never
 * creates a Map entry: only a save does, so merely viewing a cart cannot grow the map.
 */
export function getQualifiedRaw(cartId: string): string | null {
    const item = qualifiedItems.get(cartId);
    if (item) return item.get();
    try {
        return window.sessionStorage.getItem(QUALIFIED_KEY_PREFIX + cartId);
    } catch {
        return null;
    }
}

function qualifiedItem(cartId: string): SafeSessionItem {
    let item = qualifiedItems.get(cartId);
    if (!item) {
        item = safeSessionItem(QUALIFIED_KEY_PREFIX + cartId);
        qualifiedItems.set(cartId, item);
    }
    return item;
}

function isAddress(a: unknown): a is QualifiedAddress {
    const v = a as Partial<QualifiedAddress> | null;
    return !!v && typeof v.street === 'string' && typeof v.number === 'string' && typeof v.city === 'string' && typeof v.zip === 'string';
}

/**
 * Remember, per cart and per offering, in this tab only (sessionStorage), the address the user qualified
 * when they added that offering, so checkout can show it. The BFF links no cart to a qualification
 * session, so this is a frontend hint: checkout only ever shows it for lines that are still in the cart
 * (see qualifiedGroups). Lines are merged on add, never overwritten: adding another offering for a
 * different address keeps the earlier line's address. The same offering added again for a different
 * address is marked ambiguous and not shown.
 */
export function saveQualifiedService(cartId: string, address: QualifiedAddress, offeringId: string, service: string): void {
    const lines = getQualifiedLines(cartId);
    const previous = lines[offeringId];
    const conflict = !!previous && (previous.ambiguous || JSON.stringify(previous.address) !== JSON.stringify(address));
    lines[offeringId] = conflict ? { address, service, ambiguous: true } : { address, service };
    qualifiedItem(cartId).set(JSON.stringify({ lines }));
    notifyQualified();
}

/** The remembered lines for a cart ({} when none, from another tab, or malformed). */
export function getQualifiedLines(cartId: string): Record<string, QualifiedLine> {
    const raw = getQualifiedRaw(cartId);
    if (!raw) return {};
    try {
        const v = JSON.parse(raw) as { lines?: unknown } | null;
        const entries = Object.entries((v?.lines ?? {}) as Record<string, Partial<QualifiedLine> | null>);
        const out: Record<string, QualifiedLine> = {};
        for (const [id, l] of entries) {
            if (l && isAddress(l.address) && typeof l.service === 'string') {
                out[id] = { address: l.address, service: l.service, ...(l.ambiguous === true ? { ambiguous: true } : {}) };
            }
        }
        return out;
    } catch {
        return {};
    }
}

/**
 * The address/service rows to show at checkout, derived from the CURRENT cart lines only: a line that
 * was removed has no row, a line with no remembered qualification (e.g. an add-on) is not labelled, and
 * lines for different addresses come back as separate groups (never one address for a mixed cart).
 */
export function qualifiedGroups(cartId: string, items: { offeringId: string }[]): QualifiedGroup[] {
    const lines = getQualifiedLines(cartId);
    const groups = new Map<string, QualifiedGroup>();
    for (const item of items) {
        const line = lines[item.offeringId];
        if (!line || line.ambiguous) continue;
        const key = JSON.stringify(line.address);
        const group = groups.get(key) ?? { address: line.address, services: [] };
        if (!group.services.includes(line.service)) group.services.push(line.service);
        groups.set(key, group);
    }
    return [...groups.values()];
}

/**
 * Services of the CURRENT cart lines whose address is ambiguous (the same offering was added for two
 * addresses), so checkout can say why those lines carry no address.
 */
export function ambiguousServices(cartId: string, items: { offeringId: string }[]): string[] {
    const lines = getQualifiedLines(cartId);
    const out: string[] = [];
    for (const item of items) {
        const line = lines[item.offeringId];
        if (line?.ambiguous && !out.includes(line.service)) out.push(line.service);
    }
    return out;
}

/** Forget the remembered qualification of one cart (its order completed). */
export function removeQualifiedService(cartId: string): void {
    qualifiedItem(cartId).remove();
    qualifiedItems.delete(cartId);
    notifyQualified();
}

/** Forget every remembered qualification (logout): a later user in this tab must never see an earlier user's address. */
export function clearAllQualifiedServices(): void {
    try {
        const keys: string[] = [];
        for (let i = 0; i < window.sessionStorage.length; i++) {
            const k = window.sessionStorage.key(i);
            if (k?.startsWith(QUALIFIED_KEY_PREFIX)) keys.push(k);
        }
        keys.forEach((k) => window.sessionStorage.removeItem(k));
    } catch {
        // sessionStorage unusable: only the in-memory copies exist.
    }
    qualifiedItems.forEach((item) => item.remove());
    qualifiedItems.clear();
    notifyQualified();
}
