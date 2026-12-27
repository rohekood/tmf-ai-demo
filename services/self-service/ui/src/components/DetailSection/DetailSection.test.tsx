import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { readdirSync, readFileSync } from 'node:fs';
import { join } from 'node:path';
import { describe, expect, it, vi } from 'vitest';
import { Button } from '../button/Button';
import { DetailSection } from './DetailSection';

describe('DetailSection', () => {
    it('renders the title as an h2 and labels the section by it', () => {
        render(<DetailSection title="Contact Mediums"><p>body</p></DetailSection>);
        const heading = screen.getByRole('heading', { level: 2, name: 'Contact Mediums' });
        expect(screen.queryAllByRole('heading', { level: 3 })).toHaveLength(0);
        expect(screen.getByRole('region', { name: 'Contact Mediums' })).toContainElement(heading);
        expect(screen.getByText('body')).toBeInTheDocument();
    });

    it('gives every section its own id so labels never collide', () => {
        render(<><DetailSection title="A" /><DetailSection title="B" /></>);
        expect(screen.getByRole('region', { name: 'A' })).not.toBe(screen.getByRole('region', { name: 'B' }));
    });

    it('shows no badge, no actions and no empty text when none are given', () => {
        const { container } = render(<DetailSection title="Overview"><p>body</p></DetailSection>);
        expect(container.querySelector('.badge')).toBeNull();
        expect(container.querySelector('.detail-section__actions')).toBeNull();
        expect(container.querySelector('.empty-text')).toBeNull();
    });

    it('renders the count through a StatusBadge that a screen reader hears as "3 items"', () => {
        const { container } = render(<DetailSection title="Identifications" count={3}><p>rows</p></DetailSection>);
        const badge = container.querySelector('.badge');
        expect(badge).toHaveClass('badge', 'badge-neutral');
        expect(badge).toHaveTextContent('3 items');
        expect(within(badge as HTMLElement).getByText('items')).toHaveClass('sr-only');
        expect(screen.getByText('rows')).toBeInTheDocument();
    });

    it('uses the count label as the visible noun when given', () => {
        const { container } = render(<DetailSection title="Pricing" count={2} countLabel="Prices"><p>rows</p></DetailSection>);
        expect(container.querySelector('.badge')).toHaveTextContent('2 Prices');
        expect(container.querySelector('.sr-only')).toBeNull();
    });

    it('shows the empty text instead of the children when the count is 0', () => {
        render(<DetailSection title="Tax Exemptions" count={0} emptyText="No tax exemptions"><p>rows</p></DetailSection>);
        expect(screen.getByText('No tax exemptions')).toHaveClass('empty-text');
        expect(screen.queryByText('rows')).toBeNull();
        // The zero is still announced, with its meaning.
        expect(screen.getByRole('region', { name: 'Tax Exemptions' })).toHaveTextContent('0 items');
    });

    it('shows the children when the count is above 0, even with an empty text', () => {
        render(<DetailSection title="T" count={1} emptyText="Nothing"><p>rows</p></DetailSection>);
        expect(screen.getByText('rows')).toBeInTheDocument();
        expect(screen.queryByText('Nothing')).toBeNull();
    });

    it('keeps the children when empty but no empty text is given (the children own their fallback)', () => {
        render(<DetailSection title="T" count={0}><p>own fallback</p></DetailSection>);
        expect(screen.getByText('own fallback')).toBeInTheDocument();
    });

    it('honours isEmpty over the count (sections without a count)', () => {
        const { rerender } = render(<DetailSection title="Credit Profile" isEmpty emptyText="No credit profile"><p>score</p></DetailSection>);
        expect(screen.getByText('No credit profile')).toBeInTheDocument();
        expect(screen.queryByText('score')).toBeNull();
        rerender(<DetailSection title="Credit Profile" isEmpty={false} emptyText="No credit profile"><p>score</p></DetailSection>);
        expect(screen.getByText('score')).toBeInTheDocument();
        expect(screen.queryByText('No credit profile')).toBeNull();
    });

    it('renders an icon before the title without changing the heading name', () => {
        render(<DetailSection title="Privacy" icon={<svg data-testid="icon" aria-hidden="true" />} />);
        const heading = screen.getByRole('heading', { level: 2, name: 'Privacy' });
        expect(within(heading).getByTestId('icon')).toBeInTheDocument();
    });

    it('renders actions in the header and they work', async () => {
        const onClick = vi.fn();
        render(<DetailSection title="Interactions" actions={<Button onClick={onClick}>Log</Button>} />);
        const button = screen.getByRole('button', { name: 'Log' });
        expect(button.parentElement).toHaveClass('detail-section__actions');
        await userEvent.click(button);
        expect(onClick).toHaveBeenCalledTimes(1);
    });

    it('adds the extra class to the card', () => {
        render(<DetailSection title="T" className="mt-4" />);
        expect(screen.getByRole('region', { name: 'T' })).toHaveClass('card', 'detail-section', 'mt-4');
    });
});

describe('detail section stylesheets', () => {
    // Vitest replaces imported CSS with an empty string, so read the files from disk.
    const srcDir = join(__dirname, '..', '..');
    const sheets = readdirSync(srcDir, { recursive: true, encoding: 'utf8' })
        .filter((f) => f.endsWith('.css'))
        .map((f) => [f, readFileSync(join(srcDir, f), 'utf8')] as const);

    it('defines .empty-text exactly once, in the global stylesheet', () => {
        const defining = sheets.filter(([, css]) => /^\.empty-text\s*\{/m.test(css)).map(([f]) => f);
        expect(defining).toEqual(['index.css']);
    });

    it('uses colour tokens only (no hex or rgb literals)', () => {
        const css = readFileSync(join(__dirname, 'DetailSection.css'), 'utf8');
        expect(css).not.toMatch(/#[0-9a-fA-F]{3,8}\b|rgba?\(/);
        expect(css).toMatch(/var\(--text\)/);
    });

    it('leaves no old per-page definitions of the section header', () => {
        const all = sheets.map(([, css]) => css).join('\n');
        expect(all).not.toMatch(/\.count-badge|\.detail-card|\.info-card|\.badge-secondary/);
    });
});
