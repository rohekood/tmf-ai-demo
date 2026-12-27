import { render, screen } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, it, expect, vi } from 'vitest';
import { useNotification } from './Toast';
import { Modal } from '../../../components/dialogs/Modal';
import { NotificationProvider } from './ToastProvider';

const TestComponent = () => {
    const { showToast } = useNotification();
    return (
        <div>
            <button onClick={() => showToast('Success Message', 'success')}>Show Success</button>
            <button onClick={() => showToast('Error Message', 'error')}>Show Error</button>
        </div>
    );
};

describe('Toast Component', () => {

    it('shows toast when function is called', async () => {
        const user = userEvent.setup();
        render(
            <NotificationProvider>
                <TestComponent />
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /show success/i }));

        const toast = await screen.findByRole('alert');
        expect(toast).toHaveTextContent('Success Message');
        expect(toast).toHaveClass('toast--success');
    });

    it('shows error toast', async () => {
        const user = userEvent.setup();
        render(
            <NotificationProvider>
                <TestComponent />
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /show error/i }));

        const toast = await screen.findByRole('alert');
        expect(toast).toHaveTextContent('Error Message');
        expect(toast).toHaveClass('toast--error');
    });

    it('closes toast when close button is clicked', async () => {
        const user = userEvent.setup();

        render(
            <NotificationProvider>
                <TestComponent />
            </NotificationProvider>
        );

        await user.click(screen.getByRole('button', { name: /show success/i }));

        const toast = await screen.findByRole('alert');
        expect(toast).toBeInTheDocument();

        // Click the close button
        const closeButton = toast.querySelector('.toast-close');
        expect(closeButton).toBeInTheDocument();
        await user.click(closeButton!);

        // Toast should be gone
        expect(screen.queryByRole('alert')).not.toBeInTheDocument();
    });
});

describe('Toast while a Modal is open', () => {
    it('stays exposed to assistive technology (not aria-hidden, nor any ancestor)', async () => {
        const user = userEvent.setup();
        render(
            <NotificationProvider>
                <main>page</main>
                <Modal open onClose={() => {}} title="Delete?">
                    <TestComponent />
                </Modal>
            </NotificationProvider>
        );
        // Radix hides every other body subtree, so the page itself must be inaccessible here.
        expect(screen.queryByRole('main')).not.toBeInTheDocument();

        await user.click(screen.getByRole('button', { name: /show success/i }));

        const toast = screen.getByRole('alert');
        expect(toast).toHaveTextContent('Success Message');
        for (let el: HTMLElement | null = toast; el; el = el.parentElement) {
            expect(el).not.toHaveAttribute('aria-hidden', 'true');
        }
    });
});

describe('useNotification outside a provider', () => {
    it('throws a descriptive error', () => {
        const Probe = () => { useNotification(); return null };
        const spy = vi.spyOn(console, 'error').mockImplementation(() => {});
        expect(() => render(<Probe />)).toThrow('useNotification must be used within a NotificationProvider');
        spy.mockRestore();
    });
});
