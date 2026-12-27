import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { StatusBadge } from './StatusBadge';
import { normaliseStatus, STATUS_TONES, toneFor } from './tones';

describe('StatusBadge', () => {
    it('renders the status as label with the mapped tone', () => {
        render(<StatusBadge status="active" />);
        const el = screen.getByText('active');
        expect(el).toHaveClass('badge', 'badge-success', 'badge-capitalize');
    });

    it.each(Object.entries(STATUS_TONES))('maps %s to %s', (status, tone) => {
        expect(toneFor(status)).toBe(tone);
        render(<StatusBadge status={status} />);
        expect(screen.getByText(status)).toHaveClass(`badge-${tone}`);
    });

    it('is case-insensitive without changing the label', () => {
        render(<StatusBadge status="Retired" />);
        expect(screen.getByText('Retired')).toHaveClass('badge-danger');
    });

    it('falls back to neutral for unmapped statuses', () => {
        render(<StatusBadge status="Mystery" />);
        expect(screen.getByText('Mystery')).toHaveClass('badge-neutral');
    });

    it('lets an explicit tone override the map', () => {
        render(<StatusBadge status="active" tone="danger" />);
        expect(screen.getByText('active')).toHaveClass('badge-danger');
    });

    it('renders children in place of the status and supports uppercase', () => {
        render(
            <StatusBadge status="command" uppercase>
                <b>custom</b>
            </StatusBadge>,
        );
        const el = screen.getByText('custom').parentElement!;
        expect(el).toHaveClass('badge-info', 'badge-upper');
        expect(el).not.toHaveClass('badge-capitalize');
    });

    it.each([
        ['Published', 'success'],
        ['PENDING', 'warning'],
        ['IN_PROGRESS', 'info'],
        ['InProgress', 'info'],
        ['Obsolete', 'danger'],
        ['Closed', 'neutral'],
        ['DeletionPending', 'warning'],
        ['Cancelled', 'danger'],
        ['FAILED', 'danger'],
        ['TIMED_OUT', 'danger'],
        ['Error', 'danger'],
        ['Qualified', 'success'],
        ['Unqualified', 'warning'],
        ['In-Progress', 'info'],
        ['IN FLIGHT', 'info'],
        ['Inventory Reserved', 'info'],
        ['INVENTORY_RESERVED', 'info'],
        ['in progress', 'info'],
        ['deletion-pending', 'warning'],
        ['Deletion Pending', 'warning'],
        ['PAYMENT_AUTHORIZED', 'info'],
        ['PAYMENT_FAILED', 'danger'],
    ])('maps backend status %s to %s', (status, tone) => {
        expect(toneFor(status)).toBe(tone);
    });

    it('renders draft and inactive neutral (no legacy amber/red meaning)', () => {
        expect(toneFor('Draft')).toBe('neutral');
        expect(toneFor('inactive')).toBe('neutral');
    });

    it('renders the outbox DEAD status as a danger badge', () => {
        render(<StatusBadge status="DEAD" />);
        expect(screen.getByText('DEAD')).toHaveClass('badge-danger');
        expect(toneFor('DEAD')).toBe('danger');
    });
});

describe('normaliseStatus', () => {
    it('lowercases and strips spaces, underscores and hyphens', () => {
        expect(normaliseStatus(' In-Progress__X ')).toBe('inprogressx');
    });

    it('leaves every STATUS_TONES key already normalised', () => {
        for (const key of Object.keys(STATUS_TONES)) {
            expect(normaliseStatus(key)).toBe(key);
        }
    });
});
