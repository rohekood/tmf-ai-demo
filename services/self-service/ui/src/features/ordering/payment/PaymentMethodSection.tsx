import { createElement } from 'react';
import { Button } from '../../../components/button/Button';
import { captureFor } from './providers';
import type { CapturedPaymentMethod, PaymentConfig } from './types';

export interface PaymentMethodSectionProps {
    /** The BFF's capture settings: undefined while they load or when they could not be read. */
    config: PaymentConfig | undefined;
    loading: boolean;
    failed: boolean;
    onRetry: () => void;
    /** The method the customer captured, or undefined when there is none (yet, or no longer). */
    onChange: (method: CapturedPaymentMethod | undefined) => void;
}

/**
 * The payment-method step of the checkout: the provider's hosted capture, chosen by the BFF's config.
 * Card details are typed into the provider's fields only; this page keeps the token the provider
 * returns, never the card.
 */
export function PaymentMethodSection({ config, loading, failed, onRetry, onChange }: PaymentMethodSectionProps) {
    if (loading) {
        return <p role="status" className="field-hint">Loading payment options…</p>;
    }
    if (failed || !config) {
        return (
            <div role="alert" className="stack-sm">
                <p>We could not load the payment options, so the order cannot be paid yet.</p>
                <Button variant="secondary" onClick={onRetry}>Retry</Button>
            </div>
        );
    }
    const Capture = captureFor(config.provider);
    if (!Capture) {
        return <p role="alert">Card payment is not available right now. Please try again later.</p>;
    }
    // The capture is looked up by name in a registry that is fixed at build time, not created here.
    return createElement(Capture, {
        publishableKey: config.publishableKey,
        onCapture: onChange,
        onClear: () => onChange(undefined),
    });
}
