import { describe, it, expect } from 'vitest';
import { render, screen } from '@testing-library/react';
import OrderStepTracker from './OrderStepTracker';
import type { SagaStatusResponse } from './types';

type Status = SagaStatusResponse['status'];
type Step = SagaStatusResponse['currentStep'];

function marks(status: Status, currentStep: Step) {
    render(<OrderStepTracker sagaStatus={status} currentStep={currentStep} />);
    return ['inventory', 'payment', 'order'].map((id) => screen.getByTestId(`step-${id}`).getAttribute('data-status'));
}

describe('OrderStepTracker', () => {
    it('renders all three steps', () => {
        render(<OrderStepTracker />);
        expect(screen.getByText('Inventory')).toBeInTheDocument();
        expect(screen.getByText('Payment')).toBeInTheDocument();
        expect(screen.getByText('Order Created')).toBeInTheDocument();
    });

    it('shows all steps as pending when no status provided', () => {
        expect(marks(undefined as unknown as Status, undefined as unknown as Step)).toEqual(['pending', 'pending', 'pending']);
    });

    it('shows all steps as pending while the saga is PENDING at INIT', () => {
        expect(marks('PENDING', 'INIT')).toEqual(['pending', 'pending', 'pending']);
    });

    it('highlights the step the saga is waiting on while IN_PROGRESS', () => {
        expect(marks('IN_PROGRESS', 'INVENTORY')).toEqual(['current', 'pending', 'pending']);
    });

    it('marks earlier steps completed once the saga moves on (PAYMENT)', () => {
        expect(marks('IN_PROGRESS', 'PAYMENT')).toEqual(['completed', 'current', 'pending']);
        expect(screen.getByText('In progress...')).toBeInTheDocument();
    });

    it('shows no step as started while the order is held for review, and says so', () => {
        expect(marks('HELD', 'ORDER_HOLD')).toEqual(['pending', 'pending', 'pending']);
        expect(screen.getByTestId('step-live-region')).toHaveTextContent('Order is under review: waiting for approval.');
    });

    it('marks inventory and payment completed at ORDER_CREATION', () => {
        expect(marks('IN_PROGRESS', 'ORDER_CREATION')).toEqual(['completed', 'completed', 'current']);
    });

    it('marks all steps completed when COMPLETED', () => {
        expect(marks('COMPLETED', 'ORDER_CREATION')).toEqual(['completed', 'completed', 'completed']);
    });

    it('marks inventory as failed when the saga FAILED at INVENTORY', () => {
        expect(marks('FAILED', 'INVENTORY')).toEqual(['failed', 'pending', 'pending']);
    });

    it('marks payment as failed when the saga FAILED at PAYMENT (declined, compensated)', () => {
        expect(marks('FAILED', 'PAYMENT')).toEqual(['completed', 'failed', 'pending']);
    });

    it('marks the order step as failed when the saga FAILED at ORDER_CREATION', () => {
        expect(marks('FAILED', 'ORDER_CREATION')).toEqual(['completed', 'completed', 'failed']);
    });

    it('marks the step the saga was waiting on as failed when it TIMED_OUT', () => {
        expect(marks('TIMED_OUT', 'PAYMENT')).toEqual(['completed', 'failed', 'pending']);
    });

    it('shows the failing step as failed while COMPENSATING', () => {
        expect(marks('COMPENSATING', 'PAYMENT')).toEqual(['completed', 'failed', 'pending']);
    });

    it('exposes each step state as text, not only colour', () => {
        marks('IN_PROGRESS', 'PAYMENT');
        expect(screen.getByRole('heading', { name: 'Inventory: completed' })).toBeInTheDocument();
        expect(screen.getByRole('heading', { name: 'Payment: in progress' })).toBeInTheDocument();
        expect(screen.getByRole('heading', { name: 'Order Created: pending' })).toBeInTheDocument();
    });

    it('exposes the in-progress state to assistive tech once (visible hint is aria-hidden)', () => {
        marks('IN_PROGRESS', 'PAYMENT');
        expect(screen.getByText('In progress...')).toHaveAttribute('aria-hidden', 'true');
        const exposed = Array.from(document.querySelectorAll('.step *')).filter(
            (el) => el.children.length === 0 && !el.closest('[aria-hidden="true"]') && /in progress/i.test(el.textContent ?? ''),
        );
        expect(exposed).toHaveLength(1);
    });

    it.each([
        [undefined, undefined, 'Order received; waiting to start.'],
        ['PENDING', 'INIT', 'Order received; waiting to start.'],
        ['IN_PROGRESS', 'INVENTORY', 'Inventory step in progress.'],
        ['FAILED', 'PAYMENT', 'Payment step failed.'],
        ['COMPLETED', 'ORDER_CREATION', 'Order complete: all steps completed.'],
    ] as const)('summarises %s/%s for the live region', (status, step, text) => {
        render(<OrderStepTracker sagaStatus={status} currentStep={step} />);
        expect(screen.getByTestId('step-live-region')).toHaveTextContent(text);
    });
});
