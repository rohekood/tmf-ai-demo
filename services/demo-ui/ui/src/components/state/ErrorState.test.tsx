import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, expect, it, vi } from 'vitest';
import { ErrorState } from './ErrorState';
import { errorMessage } from './variants';

describe('ErrorState', () => {
    it('renders an alert with the load error message', () => {
        render(<ErrorState subject="catalog" error={new Error('boom')} />);
        const el = screen.getByRole('alert');
        expect(el).toHaveTextContent('Failed to load catalog: boom');
        expect(el.parentElement).toHaveClass('card', 'state', 'state-error', 'state-page');
    });

    it('reads "<Subject> not found" as a status, not an alert, when there is no error', () => {
        render(<ErrorState subject="customer" />);
        expect(screen.getByRole('status')).toHaveTextContent('Customer not found');
        expect(screen.queryByRole('alert')).toBeNull();
    });

    it('maps an HTTP 404 error to the not-found message', () => {
        render(<ErrorState subject="catalog" error={{ message: 'Request failed with status code 404', response: { status: 404 } }} />);
        expect(screen.getByRole('status')).toHaveTextContent('Catalog not found');
    });

    it('keeps an HTTP 404 as a load failure when mapNotFound is false', () => {
        render(<ErrorState subject="things" variant="card" mapNotFound={false} error={{ message: 'gone', response: { status: 404 } }} />);
        expect(screen.getByRole('alert')).toHaveTextContent('Failed to load things: gone');
    });

    it('keeps other HTTP errors as load failures', () => {
        render(<ErrorState subject="catalog" error={{ message: 'bad gateway', response: { status: 502 } }} />);
        expect(screen.getByRole('alert')).toHaveTextContent('Failed to load catalog: bad gateway');
    });

    it('needs no subject when an explicit message is given', () => {
        render(<ErrorState message="Could not save" variant="card" />);
        expect(screen.getByRole('alert')).toHaveTextContent('Could not save');
    });

    it('shows an icon only on the page variant', () => {
        const page = render(<ErrorState subject="x" />);
        expect(page.container.querySelector('svg')).not.toBeNull();
        page.unmount();
        const card = render(<ErrorState subject="x" variant="card" />);
        expect(card.container.querySelector('svg')).toBeNull();
        expect(screen.getByRole('status').parentElement).toHaveClass('state-card');
    });

    it('renders a recovery action outside the live region', () => {
        render(<ErrorState subject="x" error={new Error('boom')}><a href="/back">Back</a></ErrorState>);
        const link = screen.getByRole('link', { name: 'Back' });
        expect(link).toBeInTheDocument();
        expect(screen.getByRole('alert')).not.toContainElement(link);
    });

    it('offers a Retry button outside the live region only when onRetry is given', async () => {
        const onRetry = vi.fn();
        const { rerender } = render(<ErrorState subject="x" error={new Error('boom')} onRetry={onRetry} />);
        const button = screen.getByRole('button', { name: 'Retry' });
        expect(screen.getByRole('alert')).not.toContainElement(button);
        await userEvent.click(button);
        expect(onRetry).toHaveBeenCalledTimes(1);
        rerender(<ErrorState subject="x" error={new Error('boom')} />);
        expect(screen.queryByRole('button')).toBeNull();
    });

    it('errorMessage treats a null error as not found', () => {
        expect(errorMessage('offering', null)).toBe('Offering not found');
    });
});
