import type { ComponentType } from 'react';

/**
 * A payment method the customer gave to the payment provider's hosted capture, as the provider handed it
 * back: `token` is the provider's id for the method (never card data: the card is typed into the
 * provider's own fields and never reaches our state, the BFF or any service), `method` its kind
 * ("card"), `label` how the customer recognises it ("Visa ending 4242").
 */
export interface CapturedPaymentMethod {
    token: string;
    method: string;
    label: string;
}

/**
 * What the checkout page hands a provider's capture component. The component renders the provider's
 * hosted fields, and calls `onCapture` once the provider issued a token, and `onClear` when what the
 * customer entered changed so that the token no longer stands for it.
 */
export interface PaymentCaptureProps {
    /** The provider's public, client-side key (the BFF's PAYMENT_CAPTURE_PUBLISHABLE_KEY). */
    publishableKey: string;
    onCapture: (method: CapturedPaymentMethod) => void;
    onClear: () => void;
}

/** A provider's hosted capture: one implementation per provider, registered in `captureProviders`. */
export type PaymentCaptureComponent = ComponentType<PaymentCaptureProps>;

/** GET /api/payment/config (BFF payment_config.go): which capture to load. */
export interface PaymentConfig {
    provider: string;
    publishableKey: string;
    /** True for the mock capture, a stand-in that issues test tokens. */
    mock: boolean;
}
