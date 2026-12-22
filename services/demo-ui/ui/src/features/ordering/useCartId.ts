import { useSyncExternalStore } from 'react';
import { getCartId, subscribeCartId } from './storage';

/** The active cart id (undefined when none), re-rendering when it is set or cleared in this or another tab. */
export function useCartId(): string | undefined {
    return useSyncExternalStore(subscribeCartId, getCartId);
}
