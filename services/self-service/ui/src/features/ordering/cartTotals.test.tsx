import { describe, it, expect, vi } from 'vitest';
import { fireEvent, render, screen } from '@testing-library/react';
import { ItemFee, ItemTaxRate, OneTimeFee, PRICING_NOTICE_ID, PricingNotice, TaxBreakdown } from './cartTotals';
import { hasTax, isPricing } from './cartState';
import type { Cart, CartItem } from './types';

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

    it('PricingNotice is a status region with a stable id for aria-describedby', () => {
        render(<PricingNotice />);
        expect(screen.getByRole('status')).toHaveTextContent('Pricing your cart');
        expect(screen.getByRole('status')).toHaveAttribute('id', PRICING_NOTICE_ID);
        expect(screen.queryByRole('button', { name: 'Retry' })).not.toBeInTheDocument();
    });

    it('PricingNotice says it is taking longer than expected and offers Retry once timed out', () => {
        const onRetry = vi.fn();
        render(<PricingNotice timedOut onRetry={onRetry} />);
        expect(screen.getByRole('status')).toHaveTextContent('taking longer than expected');
        expect(screen.getByRole('status')).toHaveAttribute('id', PRICING_NOTICE_ID);
        fireEvent.click(screen.getByRole('button', { name: 'Retry' }));
        expect(onRetry).toHaveBeenCalledTimes(1);
    });

    describe('OneTimeFee', () => {
        const fee = { amount: 59.99, netAmount: 49.99, taxAmount: 10, taxRate: 0.2, currency: 'EUR' };

        it('shows net, tax and gross of the fee as its own block, charged with the first bill', () => {
            render(<OneTimeFee cart={{ ...base, oneTime: fee }} />);
            expect(screen.getByTestId('cart-onetime-net')).toHaveTextContent('€49.99');
            expect(screen.getByTestId('cart-onetime-tax')).toHaveTextContent('€10.00');
            expect(screen.getByText('Tax (20%)')).toBeInTheDocument();
            expect(screen.getByTestId('cart-onetime')).toHaveTextContent('One-time install fee');
            expect(screen.getByTestId('cart-onetime-gross')).toHaveTextContent('€59.99');
            expect(screen.getByText(/charged with first bill/i)).toBeInTheDocument();
        });

        it('formats the fee in its own currency, not the cart currency', () => {
            render(<OneTimeFee cart={{ ...base, oneTime: { ...fee, currency: 'USD' } }} />);
            expect(screen.getByTestId('cart-onetime-gross')).toHaveTextContent('US$59.99');
        });

        it('shows only the gross when the reply has no net or tax, and no rate percentage without a rate', () => {
            const { rerender } = render(<OneTimeFee cart={{ ...base, oneTime: { amount: 5, currency: 'EUR' } }} />);
            expect(screen.queryByTestId('cart-onetime-net')).not.toBeInTheDocument();
            expect(screen.queryByTestId('cart-onetime-tax')).not.toBeInTheDocument();
            expect(screen.getByTestId('cart-onetime-gross')).toHaveTextContent('€5.00');
            rerender(<OneTimeFee cart={{ ...base, oneTime: { ...fee, taxRate: undefined } }} />);
            expect(screen.getByText('Tax')).toBeInTheDocument();
        });

        it.each([
            ['no fee', base],
            ['Pricing', { ...base, status: 'Pricing', oneTime: fee }],
            ['no cart', null],
        ])('renders nothing for %s', (_n, cart) => {
            const { container } = render(<OneTimeFee cart={cart as Cart | null} />);
            expect(container).toBeEmptyDOMElement();
        });
    });

    describe('ItemTaxRate', () => {
        const item: CartItem = { id: 'i', offeringId: 'o', quantity: 1, price: 49.95, currency: 'EUR' };

        it('shows the line rate as returned, e.g. a reduced rate', () => {
            render(<ItemTaxRate item={{ ...item, taxRate: 0.09 }} />);
            expect(screen.getByTestId('item-taxrate')).toHaveTextContent('incl. 9% VAT');
        });

        it('renders nothing when the rate is unknown or zero, never 0%', () => {
            const unknown = render(<ItemTaxRate item={item} />);
            expect(unknown.container).toBeEmptyDOMElement();
            const zero = render(<ItemTaxRate item={{ ...item, taxRate: 0 }} />);
            expect(zero.container).toBeEmptyDOMElement();
        });
    });

    describe('ItemFee', () => {
        const item: CartItem = { id: 'i', offeringId: 'o', quantity: 1, price: 49.95, currency: 'EUR' };

        it('shows the item fee in its own currency', () => {
            render(<ItemFee item={{ ...item, oneTime: { amount: 60, currency: 'USD' } }} />);
            expect(screen.getByTestId('item-onetime')).toHaveTextContent('+ US$60.00 one-time install fee');
        });

        it('shows the fee\'s own VAT rate, which can differ from the line\'s recurring rate', () => {
            render(<ItemFee item={{ ...item, taxRate: 0.09, oneTime: { amount: 60, currency: 'EUR', taxRate: 0.2 } }} />);
            expect(screen.getByTestId('item-onetime')).toHaveTextContent('+ €60.00 one-time install fee, incl. 20% VAT');
        });

        it('shows the fee rate on a one-time-only line (no recurring rate) and none when the fee rate is unknown', () => {
            const only = render(<ItemFee item={{ ...item, price: 0, oneTime: { amount: 60, currency: 'EUR', taxRate: 0.09 } }} />);
            expect(screen.getByTestId('item-onetime')).toHaveTextContent('one-time install fee, incl. 9% VAT');
            only.unmount();
            render(<ItemFee item={{ ...item, oneTime: { amount: 60, currency: 'EUR', taxRate: 0 } }} />);
            expect(screen.getByTestId('item-onetime')).not.toHaveTextContent('VAT');
        });

        it('renders nothing for an item without a fee', () => {
            const { container } = render(<ItemFee item={item} />);
            expect(container).toBeEmptyDOMElement();
        });
    });
});
