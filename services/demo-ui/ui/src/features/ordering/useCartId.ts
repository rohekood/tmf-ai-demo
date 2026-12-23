import { useSyncExternalStore } from 'react';
import { useAuth } from '../../auth/context';
import { getCartId, subscribeCartId } from './storage';

/**
 * The active cart id (undefined when none), re-rendering when it is set or cleared in this or another tab.
 * Also undefined while the signed-in user's ownership of the stored cart is unverified (see
 * useSessionCleanup), so a different user never requests the previous user's cart in that window.
 */
export function useCartId(): string | undefined {
    const stored = useSyncExternalStore(subscribeCartId, getCartId);
    const { ownerVerified } = useAuth();
    return ownerVerified ? stored : undefined;
}
