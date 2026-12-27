import type { LiveEvent } from '../events/useEventsWebSocket';

/** The event the cart service publishes when an add it had accepted (the BFF answered 202) fails. */
export const CART_ADD_FAILED_EVENT = 'evt.cart.item.add_failed';

export interface CartAddFailedEvent {
    eventType: typeof CART_ADD_FAILED_EVENT;
    cartId?: string;
    offeringId?: string;
    reason?: string;
    message?: string;
}

export function isCartAddFailed(event: LiveEvent): event is LiveEvent & CartAddFailedEvent {
    return event.eventType === CART_ADD_FAILED_EVENT;
}

// Why the item was not added, by the reason code of the event (docs/interfaces/shopping-cart.json).
const REASONS: Record<string, string> = {
    PRICE_NOT_SYNCED: 'its price is not available yet. Please try again in a moment.',
    QUALIFICATION_SESSION_EXPIRED: 'your availability check has expired. Please check availability again.',
    QUALIFICATION_UNAVAILABLE: 'your availability check could not be read. Please check availability again.',
    OFFERING_NOT_QUALIFIED: 'it was not part of your availability check. Please check availability again.',
    OFFERING_NOT_ELIGIBLE: 'it is not available at your address.',
};

/** The toast text: the reason it was not added, falling back to the event's own message. */
export function addFailureMessage(event: CartAddFailedEvent): string {
    const why = event.reason ? REASONS[event.reason] : undefined;
    if (why) return `The item was not added to your cart: ${why}`;
    return `The item was not added to your cart. ${event.message ?? 'Please try again.'}`;
}
