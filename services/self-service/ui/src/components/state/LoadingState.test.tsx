import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { LoadingState } from './LoadingState';

describe('LoadingState', () => {
    it('renders a status region with the subject message (page by default)', () => {
        render(<LoadingState subject="catalog" />);
        const el = screen.getByRole('status');
        expect(el).toHaveTextContent('Loading catalog...');
        expect(el).toHaveClass('state', 'state-loading', 'state-page');
    });

    it('renders the card variant with a smaller spinner', () => {
        const { container } = render(<LoadingState subject="parties" variant="card" />);
        expect(screen.getByRole('status')).toHaveClass('card', 'state-card');
        expect(container.querySelector('svg')).toHaveAttribute('width', '24');
    });

    it('renders the bare variant without card chrome', () => {
        const { container } = render(<LoadingState variant="bare" />);
        const el = screen.getByRole('status');
        expect(el).toHaveClass('state', 'state-bare');
        expect(el).not.toHaveClass('card');
        expect(container.querySelector('svg')).toHaveAttribute('width', '32');
    });

    it('uses a larger spinner for the page variant', () => {
        const { container } = render(<LoadingState subject="party" />);
        expect(container.querySelector('svg')).toHaveAttribute('width', '32');
    });

    it('reads "Loading..." without a subject', () => {
        render(<LoadingState />);
        expect(screen.getByRole('status')).toHaveTextContent(/^Loading\.\.\.$/);
    });
});
