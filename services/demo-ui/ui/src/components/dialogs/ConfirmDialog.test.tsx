import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, it, expect, vi } from 'vitest';
import { ConfirmDialog } from './ConfirmDialog';

const setup = (props: Partial<React.ComponentProps<typeof ConfirmDialog>> = {}) => {
    const onConfirm = vi.fn();
    const onCancel = vi.fn();
    render(<ConfirmDialog open title="Delete thing" message="Really?" onConfirm={onConfirm} onCancel={onCancel} {...props} />);
    return { onConfirm, onCancel };
};

describe('ConfirmDialog', () => {
    it('shows the title and message, with default labels and a non-destructive confirm', () => {
        setup();
        expect(screen.getByRole('dialog', { name: 'Delete thing' })).toHaveAccessibleDescription('Really?');
        expect(screen.getByRole('button', { name: 'Confirm' })).toHaveClass('btn-primary');
        expect(screen.getByRole('button', { name: 'Cancel' })).toBeEnabled();
    });

    it('styles a danger confirm as destructive and uses custom labels', () => {
        setup({ tone: 'danger', confirmLabel: 'Delete', cancelLabel: 'Keep' });
        expect(screen.getByRole('button', { name: 'Delete' })).toHaveClass('btn-danger');
        expect(screen.getByRole('button', { name: 'Keep' })).toBeInTheDocument();
    });

    it('calls onConfirm only from the confirm button', async () => {
        const { onConfirm, onCancel } = setup();
        await userEvent.click(screen.getByRole('button', { name: 'Confirm' }));
        expect(onConfirm).toHaveBeenCalledTimes(1);
        expect(onCancel).not.toHaveBeenCalled();
    });

    it('calls onCancel for Cancel, Escape and the close button, never onConfirm', async () => {
        const { onConfirm, onCancel } = setup();
        await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
        await userEvent.keyboard('{Escape}');
        await userEvent.click(screen.getByRole('button', { name: 'Close' }));
        expect(onCancel).toHaveBeenCalledTimes(3);
        expect(onConfirm).not.toHaveBeenCalled();
    });

    it('disables both buttons and shows a spinner while busy', () => {
        setup({ busy: true });
        expect(screen.getByRole('button', { name: 'Confirm' })).toBeDisabled();
        expect(screen.getByRole('button', { name: 'Cancel' })).toBeDisabled();
        expect(screen.getByRole('button', { name: 'Confirm' }).querySelector('.spin')).not.toBeNull();
        expect(screen.getByRole('button', { name: 'Confirm' })).toHaveAttribute('aria-busy', 'true');
        expect(screen.getByRole('button', { name: 'Cancel' })).not.toHaveAttribute('aria-busy');
    });
});
