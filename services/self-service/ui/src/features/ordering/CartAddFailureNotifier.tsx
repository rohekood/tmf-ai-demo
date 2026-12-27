import { useCallback } from 'react';
import { useQueryClient } from '@tanstack/react-query';
import { useNotification } from '../../design-system/components/common/Toast';
import { useEventsWebSocket, type LiveEvent } from '../events/useEventsWebSocket';
import { addFailureMessage, isCartAddFailed } from './addFailure';

/**
 * Tells the user when an item they added did not make it into the cart. The BFF answers "accepted"
 * before the cart service has added the item, so a later failure (price not synced after the
 * retries, an expired availability check) would otherwise leave the item silently missing. The
 * cart service publishes evt.cart.item.add_failed and the BFF delivers it on /ws/events to the
 * user it came from only. Renders nothing: it shows a toast and refetches the cart.
 */
export function CartAddFailureNotifier() {
    const { showToast } = useNotification();
    const queryClient = useQueryClient();
    const onEvent = useCallback(
        (event: LiveEvent) => {
            if (!isCartAddFailed(event)) return;
            showToast(addFailureMessage(event), 'error');
            // The failed add may have left the cart view stale (a "Pricing" spinner, a count).
            void queryClient.invalidateQueries({ queryKey: event.cartId ? ['cart', event.cartId] : ['cart'] });
        },
        [showToast, queryClient],
    );
    useEventsWebSocket(onEvent);
    return null;
}
