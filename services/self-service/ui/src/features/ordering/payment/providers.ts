import { MockCapture } from './MockCapture';
import type { PaymentCaptureComponent } from './types';

/**
 * The hosted captures this build can render, by the provider name the BFF configures
 * (PAYMENT_CAPTURE_PROVIDER). A real provider is one more entry here: a component that mounts the
 * provider's hosted fields with the publishable key and reports the token it issues. A provider the BFF
 * names that is not listed cannot be rendered, and the checkout says so rather than guessing.
 */
export const captureProviders: Readonly<Record<string, PaymentCaptureComponent>> = {
    mock: MockCapture,
};

export const captureFor = (provider: string): PaymentCaptureComponent | undefined =>
    Object.hasOwn(captureProviders, provider) ? captureProviders[provider] : undefined;
