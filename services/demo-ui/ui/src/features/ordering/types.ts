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
    /** "generic" = anonymous base price; "customer" = segment/tier price. */
    priceType?: 'generic' | 'customer';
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
}

/** The cart service's reply (also tolerates the older flat shape: numeric item price, totalPrice, currency). */
export interface CartWire {
    id: string;
    status?: string;
    totalPrice?: number;
    totalPriceAmount?: number;
    totalNetAmount?: number;
    totalTaxAmount?: number;
    taxRate?: number;
    totalPriceCurrency?: string;
    currency?: string;
    items?: Array<{
        id: string;
        offeringId: string;
        quantity: number;
        name?: string;
        currency?: string;
        unitAmount?: number;
        price?: number | { amount?: number; currency?: string };
    }>;
}

export interface CheckoutRequest {
    cartId: string;
    customerId: string;
    paymentDetails: {
        method: string;
        token: string;
    };
}

/** Saga statuses and steps as POCV reports them (services/pocv/internal/core/domain/saga.go). */
export type SagaStatus = 'PENDING' | 'IN_PROGRESS' | 'COMPLETED' | 'FAILED' | 'COMPENSATING' | 'TIMED_OUT';
export type SagaStep = 'INIT' | 'INVENTORY' | 'PAYMENT' | 'ORDER_CREATION';

/**
 * Body of GET /api/orders/saga/{sagaId}: the POCV saga instance (contract fixture:
 * docs/contracts/saga-status-completed.json). `status` is the lifecycle, `currentStep` the
 * step the saga is at (or failed at). POCV does not report a failure reason. `orderId` is
 * the order Order Management created; POCV sets it once the saga is COMPLETED and omits it
 * before, so OrderStatusPage redirects to the confirmation page only when it is present.
 */
export interface SagaStatusResponse {
    id: string;
    cartId: string;
    status: SagaStatus;
    currentStep: SagaStep;
    orderId?: string;
}
