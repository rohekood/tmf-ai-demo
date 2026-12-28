import { useState } from 'react';
import { Button } from '../../../components/button/Button';
import type { PaymentCaptureProps } from './types';

/**
 * The test cards of the mock capture. `token` is a prefix: a real provider issues a fresh token per
 * capture, so a nonce is added. `pm-declined` is the one method the mock gateway of Account Payment always
 * refuses (services/account-payment internal/adapter/gateway DecliningMethod), so a decline can be tried.
 */
const TEST_CARDS = [
    { id: 'visa', label: 'Visa ending 4242', token: 'tok_mock_visa_4242' },
    { id: 'mastercard', label: 'Mastercard ending 5555', token: 'tok_mock_mc_5555' },
    { id: 'declined', label: 'Card that is declined', token: 'pm-declined', fixed: true },
] as const;

// getRandomValues, not randomUUID: the latter exists in secure contexts only, and the mock runs on
// plain-http staging hosts too.
const nonce = (): string =>
    Array.from(crypto.getRandomValues(new Uint8Array(4)), (b) => b.toString(16).padStart(2, '0')).join('');

/**
 * The stand-in for the payment provider's hosted card fields, for tests, staging and local runs (the BFF
 * offers it only when PAYMENT_CAPTURE_PROVIDER is "mock", which it refuses in production unless allowed).
 * Like the real thing it never holds card data: the customer picks a test card and the component issues a
 * test token for it, as a provider's capture would after tokenising the card in its own frame.
 */
export function MockCapture({ onCapture, onClear }: PaymentCaptureProps) {
    const [card, setCard] = useState<(typeof TEST_CARDS)[number]>(TEST_CARDS[0]);
    const [captured, setCaptured] = useState(false);

    const choose = (next: (typeof TEST_CARDS)[number]) => {
        setCard(next);
        // A token stands for the card it was issued for: another card makes it void.
        if (captured) {
            setCaptured(false);
            onClear();
        }
    };

    const capture = () => {
        setCaptured(true);
        onCapture({ token: 'fixed' in card ? card.token : `${card.token}_${nonce()}`, method: 'card', label: card.label });
    };

    return (
        <fieldset className="checkout-methods" aria-describedby="mock-capture-note">
            <legend className="checkout-methods__legend">Test card</legend>
            {TEST_CARDS.map((option) => (
                <label key={option.id} className="checkbox-row">
                    <input
                        type="radio"
                        name="mock-card"
                        value={option.id}
                        checked={card.id === option.id}
                        onChange={() => choose(option)}
                    />
                    <span>{option.label}</span>
                </label>
            ))}
            <p id="mock-capture-note" className="field-hint" role="note">
                Test mode: this stands in for the payment provider&apos;s secure card form. No real card is used and
                nothing is charged.
            </p>
            <Button variant="secondary" onClick={capture} disabled={captured}>
                {captured ? 'Card added' : 'Use this card'}
            </Button>
        </fieldset>
    );
}
