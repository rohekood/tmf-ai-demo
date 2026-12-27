import { createRef } from 'react';
import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { MemoryRouter } from 'react-router-dom';
import { describe, expect, it, vi } from 'vitest';
import { Button, ButtonLink } from './Button';
import { buttonClassName } from './buttonClassName';

describe('buttonClassName', () => {
    it('defaults to the md primary button', () => {
        expect(buttonClassName()).toBe('btn btn-primary');
    });

    it.each(['primary', 'secondary', 'ghost', 'success', 'danger', 'link'] as const)('maps %s to its .btn-* class', (variant) => {
        expect(buttonClassName({ variant })).toBe(`btn btn-${variant}`);
    });

    it('adds the size class for sm and lg only', () => {
        expect(buttonClassName({ size: 'sm' })).toBe('btn btn-primary btn--sm');
        expect(buttonClassName({ size: 'lg' })).toBe('btn btn-primary btn--lg');
        expect(buttonClassName({ size: 'md' })).toBe('btn btn-primary');
    });

    it('adds btn--block for block, in a stable order, and appends className last', () => {
        expect(buttonClassName({ variant: 'success', size: 'lg', block: true, className: 'mt-3' }))
            .toBe('btn btn-success btn--lg btn--block mt-3');
    });

    it('maps the icon variants to .btn-icon without .btn, ignoring size and block', () => {
        expect(buttonClassName({ variant: 'icon', size: 'sm', block: true })).toBe('btn-icon');
        expect(buttonClassName({ variant: 'icon-danger', className: 'x' })).toBe('btn-icon btn-icon--danger x');
        expect(buttonClassName({ variant: 'icon-outline', size: 'lg', block: true })).toBe('btn-icon btn-icon--outline');
    });

    it('stacks the danger modifier on the outline icon variant', () => {
        expect(buttonClassName({ variant: 'icon-outline-danger', className: 'x' }))
            .toBe('btn-icon btn-icon--outline btn-icon--outline-danger x');
    });
});

describe('Button', () => {
    it('renders a native button with the variant classes', () => {
        render(<Button variant="secondary" size="sm" block className="extra">Save</Button>);
        expect(screen.getByRole('button', { name: 'Save' })).toHaveClass('btn', 'btn-secondary', 'btn--sm', 'btn--block', 'extra');
    });

    it('defaults to type="button" so it never submits a surrounding form by accident', async () => {
        const onSubmit = vi.fn((e: React.FormEvent) => e.preventDefault());
        render(<form onSubmit={onSubmit}><Button>Plain</Button></form>);
        const button = screen.getByRole('button', { name: 'Plain' });
        expect(button).toHaveAttribute('type', 'button');
        await userEvent.click(button);
        expect(onSubmit).not.toHaveBeenCalled();
    });

    it('submits the form when type="submit" is passed', async () => {
        const onSubmit = vi.fn((e: React.FormEvent) => e.preventDefault());
        render(<form onSubmit={onSubmit}><Button type="submit">Send</Button></form>);
        expect(screen.getByRole('button', { name: 'Send' })).toHaveAttribute('type', 'submit');
        await userEvent.click(screen.getByRole('button', { name: 'Send' }));
        expect(onSubmit).toHaveBeenCalledTimes(1);
    });

    it('forwards native props: onClick, aria-label, style, form, title', async () => {
        const onClick = vi.fn();
        render(<Button onClick={onClick} aria-label="Remove row 1" style={{ alignSelf: 'flex-start' }} form="f" title="t">x</Button>);
        const button = screen.getByRole('button', { name: 'Remove row 1' });
        expect(button).toHaveStyle({ alignSelf: 'flex-start' });
        expect(button).toHaveAttribute('form', 'f');
        expect(button).toHaveAttribute('title', 't');
        await userEvent.click(button);
        expect(onClick).toHaveBeenCalledTimes(1);
    });

    it('forwards the ref to the button element', () => {
        const ref = createRef<HTMLButtonElement>();
        render(<Button ref={ref}>Ref</Button>);
        expect(ref.current).toBe(screen.getByRole('button', { name: 'Ref' }));
    });

    it('is enabled and not busy by default', () => {
        render(<Button>Go</Button>);
        const button = screen.getByRole('button', { name: 'Go' });
        expect(button).toBeEnabled();
        expect(button).not.toHaveAttribute('aria-busy');
        expect(button.querySelector('.spin')).toBeNull();
    });

    it('does not fire onClick when disabled', async () => {
        const onClick = vi.fn();
        render(<Button disabled onClick={onClick}>Off</Button>);
        await userEvent.click(screen.getByRole('button', { name: 'Off' }));
        expect(screen.getByRole('button', { name: 'Off' })).toBeDisabled();
        expect(onClick).not.toHaveBeenCalled();
    });

    it('loading sets aria-busy, disables the button, keeps the label and shows a spinner', async () => {
        const onClick = vi.fn();
        render(<Button loading onClick={onClick}>Saving</Button>);
        const button = screen.getByRole('button', { name: 'Saving' });
        expect(button).toBeDisabled();
        expect(button).toHaveAttribute('aria-busy', 'true');
        expect(button.querySelector('svg.spin')).toHaveAttribute('aria-hidden', 'true');
        await userEvent.click(button);
        expect(onClick).not.toHaveBeenCalled();
    });

    it('shows the leading icon, and the spinner instead of it while loading', () => {
        const { rerender } = render(<Button icon={<svg data-testid="lead" />}>Add</Button>);
        expect(screen.getByTestId('lead')).toBeInTheDocument();
        rerender(<Button icon={<svg data-testid="lead" />} loading>Add</Button>);
        expect(screen.queryByTestId('lead')).toBeNull();
        expect(screen.getByRole('button', { name: 'Add' }).querySelectorAll('svg')).toHaveLength(1);
    });
});

describe('ButtonLink', () => {
    it('renders a router link with the button classes and forwards the ref', () => {
        const ref = createRef<HTMLAnchorElement>();
        render(
            <MemoryRouter>
                <ButtonLink ref={ref} to="/somewhere" variant="secondary" size="sm" block className="mt-3" aria-label="Go there">Go</ButtonLink>
            </MemoryRouter>,
        );
        const link = screen.getByRole('link', { name: 'Go there' });
        expect(link).toHaveAttribute('href', '/somewhere');
        expect(link).toHaveClass('btn', 'btn-secondary', 'btn--sm', 'btn--block', 'mt-3');
        expect(ref.current).toBe(link);
    });

    it('defaults to the primary variant', () => {
        render(<MemoryRouter><ButtonLink to="/x">X</ButtonLink></MemoryRouter>);
        expect(screen.getByRole('link', { name: 'X' })).toHaveClass('btn', 'btn-primary');
    });
});
