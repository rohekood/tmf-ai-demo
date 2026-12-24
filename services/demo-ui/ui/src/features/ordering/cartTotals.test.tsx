import { describe, it, expect } from 'vitest';
import { render, screen } from '@testing-library/react';
import { PricingNotice, TaxBreakdown } from './cartTotals';
import { hasTax, isPricing } from './cartState';
import type { Cart } from './types';

const base: Cart = { id: 'c', status: 'Active', items: [], totalPrice: 95.88, currency: 'EUR' };
const taxed: Cart = { ...base, netAmount: 79.9, taxAmount: 15.98, taxRate: 0.2 };

describe('cartTotals', () => {
    it('isPricing is true only for status Pricing', () => {
        expect(isPricing({ ...base, status: 'Pricing' })).toBe(true);
        expect(isPricing(base)).toBe(false);
        expect(isPricing(null)).toBe(false);
        expect(isPricing(undefined)).toBe(false);
    });

    it('hasTax needs a positive tax amount and a net amount', () => {
        expect(hasTax(taxed)).toBe(true);
        expect(hasTax({ ...taxed, taxAmount: 0 })).toBe(false);
        expect(hasTax({ ...taxed, taxAmount: undefined })).toBe(false);
        expect(hasTax({ ...taxed, netAmount: undefined })).toBe(false);
        expect(hasTax(null)).toBe(false);
    });

    it('TaxBreakdown shows net, tax and the rate as a percentage', () => {
        render(<TaxBreakdown cart={taxed} />);
        expect(screen.getByTestId('cart-net')).toHaveTextContent('€79.90');
        expect(screen.getByTestId('cart-tax')).toHaveTextContent('€15.98');
        expect(screen.getByText('Tax (20%)')).toBeInTheDocument();
    });

    it('TaxBreakdown omits the percentage when the rate is missing or zero', () => {
        const { rerender } = render(<TaxBreakdown cart={{ ...taxed, taxRate: undefined }} />);
        expect(screen.getByText('Tax')).toBeInTheDocument();
        rerender(<TaxBreakdown cart={{ ...taxed, taxRate: 0 }} />);
        expect(screen.getByText('Tax')).toBeInTheDocument();
        rerender(<TaxBreakdown cart={{ ...taxed, taxRate: 0.0825 }} />);
        expect(screen.getByText('Tax (8.25%)')).toBeInTheDocument();
    });

    it.each([
        ['no tax (inline pricing)', { ...base, netAmount: 95.88, taxAmount: 0, taxRate: 0 }],
        ['missing fields', base],
        ['Pricing', { ...taxed, status: 'Pricing' }],
        ['no cart', null],
    ])('TaxBreakdown renders nothing for %s', (_n, cart) => {
        const { container } = render(<TaxBreakdown cart={cart as Cart | null} />);
        expect(container).toBeEmptyDOMElement();
    });

    it('PricingNotice is a status region', () => {
        render(<PricingNotice />);
        expect(screen.getByRole('status')).toHaveTextContent('Pricing your cart');
    });
});
