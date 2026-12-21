import { describe, it, expect, vi } from 'vitest';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { OfferingCard } from './OfferingCard';
import type { QualifiedOffer } from './types';

const qualifiedOffer: QualifiedOffer = {
    offeringId: 'off-1',
    offeringName: 'Super Fiber 1Gbps',
    price: { amount: 49.99, currency: 'EUR', taxIncluded: false },
    eligibility: 'QUALIFIED',
};

describe('OfferingCard', () => {
    it('renders offering name, price, and currency', () => {
        render(
            <OfferingCard
                offering={qualifiedOffer}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        expect(screen.getByText('Super Fiber 1Gbps')).toBeInTheDocument();
        expect(screen.getByText(/49.99/)).toBeInTheDocument();
        expect(screen.getByText(/EUR/)).toBeInTheDocument();
    });

    it('does not show "Tax included" when taxIncluded is false', () => {
        render(
            <OfferingCard
                offering={qualifiedOffer}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        expect(screen.queryByText(/Tax included/i)).not.toBeInTheDocument();
    });

    it('shows "Tax included" when taxIncluded is true', () => {
        const withTax: QualifiedOffer = {
            ...qualifiedOffer,
            price: { ...qualifiedOffer.price, taxIncluded: true },
        };

        render(
            <OfferingCard
                offering={withTax}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        expect(screen.getByText(/Tax included/i)).toBeInTheDocument();
    });

    it('calls onAddToCart with the offering id when Add to Cart is clicked', async () => {
        const user = userEvent.setup();
        const mockAddToCart = vi.fn();

        render(
            <OfferingCard
                offering={qualifiedOffer}
                onAddToCart={mockAddToCart}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        await user.click(screen.getByRole('button', { name: /Add to Cart/i }));
        expect(mockAddToCart).toHaveBeenCalledWith('off-1');
    });

    it('disables Add to Cart button when isAddingToCart is true', () => {
        render(
            <OfferingCard
                offering={qualifiedOffer}
                onAddToCart={vi.fn()}
                isAddingToCart={true}
                isAuthenticated
            />
        );

        expect(screen.getByRole('button', { name: /Add to Cart/i })).toBeDisabled();
    });

    it('disables Add to Cart button when eligibility is NOT_AVAILABLE', () => {
        const notAvailable: QualifiedOffer = {
            ...qualifiedOffer,
            eligibility: 'NOT_AVAILABLE',
        };

        render(
            <OfferingCard
                offering={notAvailable}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        expect(screen.getByRole('button', { name: /Add to Cart/i })).toBeDisabled();
    });

    it('enables Add to Cart button when eligibility is QUALIFIED and not adding', () => {
        render(
            <OfferingCard
                offering={qualifiedOffer}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        expect(screen.getByRole('button', { name: /Add to Cart/i })).not.toBeDisabled();
    });

    it('explains a non-qualified offer without constraints and links it to the button', () => {
        render(
            <OfferingCard
                offering={{ ...qualifiedOffer, eligibility: 'NOT_AVAILABLE' }}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        const button = screen.getByRole('button', { name: /Add to Cart/i });
        expect(button).toBeDisabled();
        expect(button).toHaveAccessibleDescription('Not available at this address.');
        expect(screen.queryByRole('list')).not.toBeInTheDocument();
    });

    it('lists the constraints of a non-qualified offer in the button description', () => {
        render(
            <OfferingCard
                offering={{ ...qualifiedOffer, eligibility: 'NOT_AVAILABLE', constraints: ['No free port', 'Out of area'] }}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        expect(screen.getAllByRole('listitem')).toHaveLength(2);
        expect(screen.getByRole('button', { name: /Add to Cart/i })).toHaveAccessibleDescription(
            /No free port.*Out of area/
        );
    });

    it('hides the price of a non-qualified offer that could not be priced', () => {
        render(
            <OfferingCard
                offering={{
                    ...qualifiedOffer,
                    price: { amount: 0, currency: '', taxIncluded: false },
                    eligibility: 'NOT_AVAILABLE',
                    constraints: ['Pricing unavailable'],
                }}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated
            />
        );

        expect(screen.queryByText('0')).not.toBeInTheDocument();
        expect(screen.getByText('Pricing unavailable')).toBeInTheDocument();
    });

    it('hides the standard-price note when the price block is hidden', () => {
        render(
            <OfferingCard
                offering={{
                    ...qualifiedOffer,
                    priceType: 'generic',
                    price: { amount: 0, currency: '', taxIncluded: false },
                    eligibility: 'NOT_AVAILABLE',
                    constraints: ['Pricing unavailable'],
                }}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated={false}
            />
        );

        expect(screen.queryByText(/Standard price/)).not.toBeInTheDocument();
    });

    it('shows the standard-price note next to a visible generic price', () => {
        render(
            <OfferingCard
                offering={{ ...qualifiedOffer, priceType: 'generic' }}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated={false}
            />
        );

        expect(screen.getByText(/Standard price/)).toBeInTheDocument();
    });

    it('shows no reason or description for a qualified offer', () => {
        render(<OfferingCard offering={qualifiedOffer} onAddToCart={vi.fn()} isAddingToCart={false} isAuthenticated />);

        expect(screen.queryByText(/Not available/)).not.toBeInTheDocument();
        expect(screen.getByRole('button', { name: /Add to Cart/i })).not.toHaveAttribute('aria-describedby');
    });

    it('labels the button "Sign in to add to cart" for anonymous visitors on a qualified offer', () => {
        render(
            <OfferingCard offering={qualifiedOffer} onAddToCart={vi.fn()} isAddingToCart={false} isAuthenticated={false} />
        );

        expect(screen.getByRole('button', { name: 'Sign in to add to cart' })).toBeEnabled();
    });

    it('shows the authenticated label only when the visitor is authenticated', () => {
        const { rerender } = render(
            <OfferingCard offering={qualifiedOffer} onAddToCart={vi.fn()} isAddingToCart={false} isAuthenticated={false} />
        );
        expect(screen.getByRole('button', { name: 'Sign in to add to cart' })).toBeInTheDocument();

        rerender(<OfferingCard offering={qualifiedOffer} onAddToCart={vi.fn()} isAddingToCart={false} isAuthenticated />);
        expect(screen.getByRole('button', { name: 'Add to Cart' })).toBeInTheDocument();
    });

    it('keeps the Add to Cart label for anonymous visitors on a non-qualified offer', () => {
        render(
            <OfferingCard
                offering={{ ...qualifiedOffer, eligibility: 'NOT_AVAILABLE' }}
                onAddToCart={vi.fn()}
                isAddingToCart={false}
                isAuthenticated={false}
            />
        );

        expect(screen.getByRole('button', { name: 'Add to Cart' })).toBeDisabled();
    });
});
