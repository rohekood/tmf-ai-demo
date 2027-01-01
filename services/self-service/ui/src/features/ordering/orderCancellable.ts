/**
 * States in which no cancel can succeed, so the order view does not offer one (a customer would open the
 * dialog only to get a 409). TMF622 v4 productOrder states and what cancelProductOrder means for them:
 *  - `cancelled`: already cancelled (the page shows the "Order cancelled" notice instead);
 *  - `rejected`, `failed`: final, nothing left to take back;
 *  - `assessingCancellation`, `pendingCancellation`: a cancel request is already under way (TMF622's own
 *    states for it), asking again is meaningless;
 *  - `held`: TMF622 would allow it, but Order Management decides a held order by the credit review (reject it)
 *    and answers 409 to a customer cancel.
 * Every other state, and a state the order does not carry, still offers the button: Order Management alone
 * knows whether the order's fulfilment has completed or an installation is recorded, so that rule is not
 * copied here and a 409 from it is shown as the server's reason.
 */
const NOT_CANCELLABLE = new Set(['cancelled', 'rejected', 'failed', 'held', 'assessingCancellation', 'pendingCancellation']);

/** True when the order view should offer the cancel button for an order in this TMF622 state. */
export const canOfferCancel = (state?: string): boolean => !state || !NOT_CANCELLABLE.has(state);
