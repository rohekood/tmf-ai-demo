import { useId } from 'react';
import './ordering.css';
import type { QualifiedOffer } from './types';
import { formatMoney } from '../../lib/format';
import { Button } from '../../components/button/Button';

interface OfferingCardProps {
    offering: QualifiedOffer;
    onAddToCart: (offeringId: string) => void;
    isAddingToCart: boolean;
    /** Anonymous visitors are sent to sign in when they add; label the button accordingly. */
    isAuthenticated: boolean;
}

export function OfferingCard({ offering, onAddToCart, isAddingToCart, isAuthenticated }: OfferingCardProps) {
    const reasonId = useId();
    const eligible = offering.eligibility === 'QUALIFIED';
    const constraints = offering.constraints ?? [];
    // An unpriced NOT_AVAILABLE offer (pricing failed) has no price block, and so no price notes either.
    const showPrice = eligible || offering.price.currency !== '';
    return (
        <div className="card card--hover offering-card">
            <div>
                <h3 className="offering-card__name">{offering.offeringName}</h3>
                {showPrice && (
                    <p className="offering-card__price">
                        {formatMoney(offering.price.amount, offering.price.currency)}
                    </p>
                )}
                {offering.price.taxIncluded && (
                    <p className="offering-card__tax">Tax included</p>
                )}
                {showPrice && offering.priceType === 'generic' && (
                    <p className="offering-card__price-note">
                        {isAuthenticated
                            ? 'Standard price — your tier pricing is applied in the cart'
                            : 'Standard price — sign in for your pricing'}
                    </p>
                )}
            </div>
            {!eligible && (
                <div id={reasonId} className="offering-card__reason">
                    <p>Not available at this address.</p>
                    {constraints.length > 0 && (
                        <ul className="offering-card__constraints">
                            {constraints.map((c) => <li key={c}>{c}</li>)}
                        </ul>
                    )}
                </div>
            )}
            <Button
                variant="success"
                block
                onClick={() => onAddToCart(offering.offeringId)}
                disabled={isAddingToCart || !eligible}
                aria-describedby={eligible ? undefined : reasonId}
            >
                {eligible && !isAuthenticated ? 'Sign in to add to cart' : 'Add to Cart'}
            </Button>
        </div>
    );
}
