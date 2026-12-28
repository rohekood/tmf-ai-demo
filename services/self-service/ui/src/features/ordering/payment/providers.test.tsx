import { describe, it, expect, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { captureFor, captureProviders } from './providers';
import { MockCapture } from './MockCapture';
import { PaymentMethodSection } from './PaymentMethodSection';

describe('captureProviders', () => {
    it('knows the mock capture and nothing else by default', () => {
        expect(Object.keys(captureProviders)).toEqual(['mock']);
        expect(captureFor('mock')).toBe(MockCapture);
    });

    it.each(['stripe', '', 'constructor', 'toString', '__proto__'])('has no capture for "%s"', (name) => {
        expect(captureFor(name)).toBeUndefined();
    });
});

describe('PaymentMethodSection', () => {
    const config = { provider: 'mock', publishableKey: '', mock: true };

    it('reports a captured method, and its clearing, to the page', async () => {
        const user = userEvent.setup();
        const onChange = vi.fn();
        render(<PaymentMethodSection config={config} loading={false} failed={false} onRetry={vi.fn()} onChange={onChange} />);
        await user.click(screen.getByRole('button', { name: 'Use this card' }));
        expect(onChange).toHaveBeenLastCalledWith({ token: expect.stringMatching(/^tok_mock_visa_4242_/), method: 'card', label: 'Visa ending 4242' });
        await user.click(screen.getByRole('radio', { name: /Mastercard/ }));
        expect(onChange).toHaveBeenLastCalledWith(undefined);
    });

    it('hands the provider capture its publishable key', () => {
        const Spy = vi.fn(() => null);
        (captureProviders as Record<string, unknown>).test = Spy;
        try {
            render(<PaymentMethodSection config={{ provider: 'test', publishableKey: 'pk_test_1', mock: false }} loading={false} failed={false} onRetry={vi.fn()} onChange={vi.fn()} />);
            expect(Spy).toHaveBeenCalledWith(expect.objectContaining({ publishableKey: 'pk_test_1' }), undefined);
        } finally {
            delete (captureProviders as Record<string, unknown>).test;
        }
    });
});
