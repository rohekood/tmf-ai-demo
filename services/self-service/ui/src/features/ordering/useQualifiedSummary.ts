import { useMemo, useSyncExternalStore } from 'react';
import { ambiguousServices, getQualifiedRaw, qualifiedGroups, subscribeQualified, type QualifiedGroup } from './storage';

export interface QualifiedSummary {
    groups: QualifiedGroup[];
    /** Services of cart lines that were qualified for more than one address (shown without an address). */
    ambiguous: string[];
}

const NONE: QualifiedSummary = { groups: [], ambiguous: [] };

/**
 * The qualified address/service summary for the cart lines, reactive to the stored record: it re-renders
 * when the record changes in this tab (save, remove, clear) or a `storage` event reports a change, so the
 * Order Summary never drifts from what is stored.
 */
export function useQualifiedSummary(cartId: string | undefined, items: { offeringId: string }[] | undefined): QualifiedSummary {
    const raw = useSyncExternalStore(subscribeQualified, () => (cartId ? getQualifiedRaw(cartId) : null));
    return useMemo(() => {
        // `raw` is the change signal: groups are re-derived from the store whenever it changes.
        void raw;
        if (!cartId || !items) return NONE;
        return { groups: qualifiedGroups(cartId, items), ambiguous: ambiguousServices(cartId, items) };
    }, [raw, cartId, items]);
}
