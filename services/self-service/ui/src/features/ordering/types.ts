export interface QualificationRequest {
    address: {
        street: string;
        number: string;
        city: string;
        zip: string;
    };
    customerId?: string;
    categoryFilter?: string[];
}

export interface QualifiedOffer {
    offeringId: string;
    offeringName: string;
    price: {
        amount: number;
        currency: string;
        taxIncluded: boolean;
    };
    /** "generic" = the catalog base price; customer-tier discounts are applied by Pricing in the cart. */
    priceType?: 'generic';
    eligibility: 'QUALIFIED' | 'NOT_AVAILABLE';
    constraints?: string[];
}

export interface QualificationResult {
    sessionId: string;
    status: 'Qualified' | 'Unqualified' | 'Error';
    qualifiedOffers: QualifiedOffer[];
    unavailabilityReason?: string;
}

export interface QualificationSession {
    id: string;
    state: string;
    address: {
        street: string;
        city: string;
        postcode: string;
        country: string;
    };
    qualifiedOfferings: Array<{
        offeringId: string;
        name: string;
        description?: string;
        price: number;
        currency: string;
    }>;
}

export interface CartItemRequest {
    cartId?: string;
    /** The logged-in customer; the cart stores it and Pricing prices by it. */
    customerId?: string;
    offeringId: string;
    qualificationSessionId?: string;
    quantity: number;
}

export interface AddCartItemResponse {
    cartId: string;
}

export interface CartItem {
    id: string;
    offeringId: string;
    quantity: number;
    price: number;
    currency: string;
    name?: string; // Optional if BFF resolves it
    /** The item's one-time fee (itemPrice priceType oneTime); absent when the item has none. */
    oneTime?: OneTimePrice;
    /** The line's own VAT rate as a fraction (itemPrice recurring taxRate); undefined when the reply has none. */
    taxRate?: number;
}

/**
 * A one-time price (an install fee) next to the recurring one: net, VAT and gross as the cart
 * priced it, in its own `currency`. The gross `amount` is net + tax; `taxRate` is a fraction.
 */
export interface OneTimePrice {
    amount: number;
    netAmount?: number;
    taxAmount?: number;
    taxRate?: number;
    currency: string;
}

/** Cart status as the shopping-cart service reports it: Pricing while Pricing has not answered. */
export type CartStatus = 'Active' | 'Pricing' | 'Closed';

/**
 * The cart as the screens use it (built by normalizeCart from the shopping-cart reply that the BFF
 * passes through: services/shopping-cart/internal/core/domain/cart.go).
 * `totalPrice` is the GROSS total (the reply's totalPriceAmount): the amount POCV authorises at
 * checkout. `netAmount`, `taxAmount` and `taxRate` (a fraction: 0.2 is 20%) explain it and are
 * absent when the reply carries none.
 */
export interface Cart {
    id: string;
    status: CartStatus | string;
    items: CartItem[];
    totalPrice: number;
    currency: string;
    netAmount?: number;
    taxAmount?: number;
    taxRate?: number;
    /** The cart's one-time fee total (cartTotalPrice priceType oneTime); absent when no item has a fee. */
    oneTime?: OneTimePrice;
    /** The TMF622 state of an order (acknowledged, inProgress, completed, cancelled...); absent for a cart. */
    state?: string;
}

/** One price entry of cartTotalPrice / itemPrice (TMF663). Fields a reply omits stay undefined. */
export interface PriceWire {
    priceType?: string;
    amount?: number;
    unitPrice?: number;
    netAmount?: number;
    taxAmount?: number;
    taxRate?: number;
    currency?: string;
}

/**
 * The cart service's reply (services/shopping-cart/internal/core/domain/cart.go). The cart's own
 * totalPrice is never set by the service (always 0), so it is not read: totalPriceAmount is the total.
 */
export interface CartWire {
    id: string;
    status?: string;
    totalPriceAmount?: number;
    totalNetAmount?: number;
    totalTaxAmount?: number;
    taxRate?: number;
    totalPriceCurrency?: string;
    /** Recurring total first, then a oneTime total when the cart has a fee. */
    cartTotalPrice?: PriceWire[];
    items?: Array<{
        id: string;
        offeringId: string;
        quantity: number;
        name?: string;
        price?: { amount?: number; currency?: string };
        /** Always sent by the cart: the recurring entry first, a oneTime entry only on an item with a fee. */
        itemPrice?: PriceWire[];
    }>;
}

/**
 * The TMF622 productOrder as GET /api/me/orders/{id} returns it (services/order-management rest_handler.go).
 * `orderTotalPrice` is the cart's price list (recurring first, a oneTime entry only with a fee) and
 * `productOrderItem` the cart's items as they were ordered; both are absent on an order stored without them.
 */
export interface OrderWire {
    id: string;
    state?: string;
    orderTotalPrice?: PriceWire[];
    productOrderItem?: CartWire['items'];
}

export interface CheckoutRequest {
    cartId: string;
    customerId: string;
    /**
     * The customer's payment method as the provider's hosted capture issued it (never card data). Required
     * by the BFF unless the cart is free (nothing to charge); then it is left out.
     */
    paymentDetails?: {
        method: string;
        token: string;
    };
}

/** Saga statuses and steps as POCV reports them (services/pocv/internal/core/domain/saga.go). */
export type SagaStatus = 'PENDING' | 'IN_PROGRESS' | 'HELD' | 'COMPLETED' | 'FAILED' | 'COMPENSATING' | 'TIMED_OUT';
export type SagaStep = 'INIT' | 'ORDER_HOLD' | 'INVENTORY' | 'PAYMENT' | 'ORDER_CREATION';

/**
 * Body of GET /api/orders/saga/{sagaId}: the POCV saga instance (contract fixture:
 * testdata/contracts/saga/reply.pocv.saga.status.completed.json). `status` is the lifecycle, `currentStep` the
 * step the saga is at (or failed at). `failureReason` is the reason code a FAILED saga ended with (omitted
 * otherwise). `orderId` is
 * the order Order Management created; POCV sets it once the saga is COMPLETED and omits it
 * before, so OrderStatusPage redirects to the confirmation page only when it is present.
 *
 * A checkout whose credit check was referred is `HELD` at `ORDER_HOLD` (docs/design/04_order_capture_saga.md
 * s.7): `orderId` is then the held order's id (present before COMPLETED), `payload.creditReferral.reasons` the
 * credit reason codes, and an operator's rejection ends the saga FAILED with `failureReason` `CREDIT_REVIEW_REJECTED`, and a review
 * conflict (the order was cancelled meanwhile) with `CREDIT_REVIEW_CONFLICT`. The other stable codes are
 * `INVENTORY_UNAVAILABLE`, `PAYMENT_FAILED` (a decline; `declineReason` is then the provider's decline code when known, e.g. `AmountAboveThreshold`; nothing else of the provider's detail is exposed) and `PAYMENT_NOT_ATTEMPTED` (an unusable cart total). A
 * `TIMED_OUT` saga carries none: its status says it.
 */
export interface SagaStatusResponse {
    id: string;
    cartId: string;
    status: SagaStatus;
    currentStep: SagaStep;
    orderId?: string;
    failureReason?: string;
    declineReason?: string;
    payload?: { creditReferral?: { reasons?: string[] } } | null;
    history?: { event?: string; reason?: string; declineReason?: string }[] | null;
}
