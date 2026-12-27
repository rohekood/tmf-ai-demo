import { render, screen } from '@testing-library/react';
import { describe, expect, it } from 'vitest';
import { FormField } from './FormField';

describe('FormField', () => {
    it('associates the label with the control through htmlFor/id', () => {
        render(
            <FormField label="Name" htmlFor="n">
                <input id="n" />
            </FormField>,
        );
        const input = screen.getByLabelText('Name');
        expect(input).toBe(document.getElementById('n'));
        expect(screen.getByText('Name')).toHaveAttribute('for', 'n');
    });

    it('adds no aria attributes to a plain field', () => {
        render(
            <FormField label="Name" htmlFor="n">
                <input id="n" />
            </FormField>,
        );
        const input = screen.getByLabelText('Name');
        expect(input).not.toHaveAttribute('aria-describedby');
        expect(input).not.toHaveAttribute('aria-invalid');
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
        expect(input.closest('.form-field')).not.toHaveClass('form-field--full');
    });

    it('links the hint to the control through aria-describedby', () => {
        render(
            <FormField label="Name" htmlFor="n" hint="Shown on invoices">
                <input id="n" />
            </FormField>,
        );
        const input = screen.getByLabelText('Name');
        const hint = screen.getByText('Shown on invoices');
        expect(hint).toHaveClass('field-hint');
        expect(hint.id).toBe('n-hint');
        expect(input).toHaveAttribute('aria-describedby', 'n-hint');
        expect(input).not.toHaveAttribute('aria-invalid');
    });

    it('announces the error, links it and marks the control invalid', () => {
        render(
            <FormField label="Name" htmlFor="n" error="Name is required">
                <input id="n" />
            </FormField>,
        );
        const input = screen.getByLabelText('Name');
        const alert = screen.getByRole('alert');
        expect(alert).toHaveTextContent('Name is required');
        expect(alert).toHaveClass('field-error');
        expect(alert.id).toBe('n-error');
        expect(input).toHaveAttribute('aria-describedby', 'n-error');
        expect(input).toHaveAttribute('aria-invalid', 'true');
    });

    it('lists the control own description, the hint and the error together', () => {
        render(
            <FormField label="Name" htmlFor="n" hint="A hint" error="An error">
                <input id="n" aria-describedby="extra" />
            </FormField>,
        );
        expect(screen.getByLabelText('Name')).toHaveAttribute('aria-describedby', 'extra n-hint n-error');
    });

    it('keeps the control own aria-describedby when there is no hint or error', () => {
        render(
            <FormField label="Name" htmlFor="n">
                <input id="n" aria-describedby="extra" />
            </FormField>,
        );
        expect(screen.getByLabelText('Name')).toHaveAttribute('aria-describedby', 'extra');
    });

    it('shows a decorative required marker and leaves required semantics to the control', () => {
        render(
            <FormField label="Name" htmlFor="n" required>
                <input id="n" required />
            </FormField>,
        );
        const marker = screen.getByText('*');
        expect(marker).toHaveAttribute('aria-hidden', 'true');
        // The label text still reads "Name *" for sighted users; the accessible name stays "Name".
        expect(screen.getByLabelText('Name *')).toBeRequired();
        expect(screen.getByRole('textbox', { name: 'Name' })).toBeRequired();
    });

    it('renders no required marker by default', () => {
        render(
            <FormField label="Name" htmlFor="n">
                <input id="n" />
            </FormField>,
        );
        expect(screen.queryByText('*')).not.toBeInTheDocument();
    });

    it('applies the full-width modifier and extra class names', () => {
        render(
            <FormField label="Notes" htmlFor="x" full className="mt-3">
                <textarea id="x" />
            </FormField>,
        );
        const wrapper = screen.getByLabelText('Notes').closest('.form-field');
        expect(wrapper).toHaveClass('form-field--full');
        expect(wrapper).toHaveClass('mt-3');
    });

    it('works with a select control', () => {
        render(
            <FormField label="Status" htmlFor="s" error="Pick one">
                <select id="s">
                    <option>A</option>
                </select>
            </FormField>,
        );
        expect(screen.getByRole('combobox', { name: 'Status' })).toHaveAttribute('aria-invalid', 'true');
    });
});
