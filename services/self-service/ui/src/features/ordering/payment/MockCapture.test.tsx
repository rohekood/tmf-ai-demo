import { describe, it, expect, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MockCapture } from './MockCapture';

describe('MockCapture', () => {
    const setup = () => {
        const onCapture = vi.fn();
        const onClear = vi.fn();
        render(<MockCapture publishableKey="" onCapture={onCapture} onClear={onClear} />);
        return { onCapture, onClear, user: userEvent.setup() };
    };

    it('issues a fresh test token for the chosen test card and never holds card data', async () => {
        const { onCapture, user } = setup();
        expect(document.querySelectorAll('input[type="text"], input[type="tel"], input[type="number"], input[type="password"]')).toHaveLength(0);

        await user.click(screen.getByRole('button', { name: 'Use this card' }));
        expect(onCapture).toHaveBeenCalledTimes(1);
        const first = onCapture.mock.calls[0][0];
        expect(first).toEqual({ token: expect.stringMatching(/^tok_mock_visa_4242_[0-9a-f]{8}$/), method: 'card', label: 'Visa ending 4242' });
        expect(screen.getByRole('button', { name: 'Card added' })).toBeDisabled();
    });

    it('issues a different token on every capture, as a provider does', async () => {
        const { onCapture, user } = setup();
        await user.click(screen.getByRole('button', { name: 'Use this card' }));
        await user.click(screen.getByRole('radio', { name: /Mastercard/ }));
        await user.click(screen.getByRole('button', { name: 'Use this card' }));
        await user.click(screen.getByRole('radio', { name: /Visa/ }));
        await user.click(screen.getByRole('button', { name: 'Use this card' }));
        const tokens = onCapture.mock.calls.map((c) => c[0].token as string);
        expect(tokens[0]).toMatch(/^tok_mock_visa_4242_/);
        expect(tokens[1]).toMatch(/^tok_mock_mc_5555_/);
        expect(tokens[2]).toMatch(/^tok_mock_visa_4242_/);
        expect(new Set(tokens).size).toBe(3);
    });

    it('issues the mock gateway\'s declining method id for the declined card, unchanged', async () => {
        const { onCapture, user } = setup();
        await user.click(screen.getByRole('radio', { name: /declined/ }));
        await user.click(screen.getByRole('button', { name: 'Use this card' }));
        expect(onCapture).toHaveBeenCalledWith({ token: 'pm-declined', method: 'card', label: 'Card that is declined' });
    });

    it('clears the token when another card is chosen after capturing, not before', async () => {
        const { onClear, user } = setup();
        await user.click(screen.getByRole('radio', { name: /Mastercard/ }));
        expect(onClear).not.toHaveBeenCalled();
        await user.click(screen.getByRole('button', { name: 'Use this card' }));
        await user.click(screen.getByRole('radio', { name: /declined/ }));
        expect(onClear).toHaveBeenCalledTimes(1);
        expect(screen.getByRole('button', { name: 'Use this card' })).toBeEnabled();
    });
});
