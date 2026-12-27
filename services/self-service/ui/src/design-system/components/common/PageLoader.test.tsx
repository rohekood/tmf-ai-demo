import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { PageLoader } from './PageLoader';

describe('PageLoader', () => {
    it('renders the shared LoadingState spinner and message', () => {
        const { container } = render(<PageLoader />);
        expect(screen.getByRole('status')).toHaveTextContent('Loading...');
        expect(container.querySelector('.state-spinner')).not.toBeNull();
    });

    it('drops the boxed card styling for route-level loading', () => {
        render(<PageLoader />);
        expect(screen.getByRole('status')).not.toHaveClass('card');
    });
});
