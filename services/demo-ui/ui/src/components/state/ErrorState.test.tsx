import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { ErrorState } from './ErrorState';
import { errorMessage } from './variants';

describe('ErrorState', () => {
    it('renders an alert with the load error message', () => {
        render(<ErrorState subject="catalog" error={new Error('boom')} />);
        const el = screen.getByRole('alert');
        expect(el).toHaveTextContent('Failed to load catalog: boom');
        expect(el).toHaveClass('card', 'state', 'state-error', 'state-page');
    });

    it('reads "<Subject> not found" when there is no error', () => {
        render(<ErrorState subject="customer" />);
        expect(screen.getByRole('alert')).toHaveTextContent('Customer not found');
    });

    it('lets an explicit message override the generated one', () => {
        render(<ErrorState subject="catalog" message="Could not save" variant="card" />);
        expect(screen.getByRole('alert')).toHaveTextContent('Could not save');
    });

    it('shows an icon only on the page variant', () => {
        const page = render(<ErrorState subject="x" />);
        expect(page.container.querySelector('svg')).not.toBeNull();
        page.unmount();
        const card = render(<ErrorState subject="x" variant="card" />);
        expect(card.container.querySelector('svg')).toBeNull();
        expect(screen.getByRole('alert')).toHaveClass('state-card');
    });

    it('renders a recovery action', () => {
        render(<ErrorState subject="x"><a href="/back">Back</a></ErrorState>);
        expect(screen.getByRole('link', { name: 'Back' })).toBeInTheDocument();
    });

    it('errorMessage treats a null error as not found', () => {
        expect(errorMessage('offering', null)).toBe('Offering not found');
    });
});
