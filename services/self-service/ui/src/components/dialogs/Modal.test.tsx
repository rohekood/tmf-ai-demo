import { createRef, useState } from 'react';
import { render, screen, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, it, expect, vi } from 'vitest';
import { Modal } from './Modal';

function Harness({ onClose = () => {} }: { onClose?: () => void }) {
    const [open, setOpen] = useState(false);
    return (
        <>
            <button onClick={() => setOpen(true)}>Open it</button>
            <Modal open={open} onClose={() => { onClose(); setOpen(false); }} title="Edit thing" description="Some details">
                <input aria-label="First" />
                <input aria-label="Second" />
            </Modal>
        </>
    );
}

describe('Modal', () => {
    it('renders nothing while closed', () => {
        render(<Modal open={false} onClose={() => {}} title="Hidden">x</Modal>);
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });

    it('is a labelled, described, modal dialog', () => {
        render(<Modal open onClose={() => {}} title="Edit thing" description="Some details">body</Modal>);
        const dialog = screen.getByRole('dialog', { name: 'Edit thing' });
        expect(dialog).toHaveAccessibleDescription('Some details');
        expect(within(dialog).getByRole('heading', { level: 2, name: 'Edit thing' })).toBeInTheDocument();
        expect(dialog).toHaveTextContent('body');
    });

    it('has no description reference when none is given', () => {
        render(<Modal open onClose={() => {}} title="Plain">body</Modal>);
        expect(screen.getByRole('dialog')).not.toHaveAttribute('aria-describedby');
    });

    it('moves focus into the dialog on open', async () => {
        render(<Harness />);
        await userEvent.click(screen.getByRole('button', { name: 'Open it' }));
        expect(screen.getByRole('dialog')).toContainElement(document.activeElement as HTMLElement);
    });

    it('focuses the Close button by default and the initialFocusRef element when one is given', () => {
        const { unmount } = render(<Modal open onClose={() => {}} title="Plain"><input aria-label="First" /></Modal>);
        expect(screen.getByRole('button', { name: 'Close' })).toHaveFocus();
        unmount();
        const ref = createRef<HTMLInputElement>();
        render(<Modal open onClose={() => {}} title="Targeted" initialFocusRef={ref}><input ref={ref} aria-label="First" /></Modal>);
        expect(screen.getByLabelText('First')).toHaveFocus();
    });

    it('falls back to the Close button when the initialFocusRef element is not mounted', () => {
        render(<Modal open onClose={() => {}} title="Empty ref" initialFocusRef={{ current: null }}>x</Modal>);
        expect(screen.getByRole('button', { name: 'Close' })).toHaveFocus();
    });

    it('traps Tab focus inside the dialog, in both directions', async () => {
        const user = userEvent.setup();
        render(<Harness />);
        await user.click(screen.getByRole('button', { name: 'Open it' }));
        const dialog = screen.getByRole('dialog');
        const stops = [
            within(dialog).getByRole('button', { name: 'Close' }),
            within(dialog).getByLabelText('First'),
            within(dialog).getByLabelText('Second'),
        ];
        stops[2].focus();
        await user.tab(); // past the last control: wraps to the first, never to the page behind
        expect(stops[0]).toHaveFocus();
        await user.tab({ shift: true }); // before the first: wraps to the last
        expect(stops[2]).toHaveFocus();
        for (let i = 0; i < 6; i++) {
            await user.tab();
            expect(dialog).toContainElement(document.activeElement as HTMLElement);
        }
    });

    it('closes on Escape and returns focus to the opener', async () => {
        const onClose = vi.fn();
        const user = userEvent.setup();
        render(<Harness onClose={onClose} />);
        const opener = screen.getByRole('button', { name: 'Open it' });
        await user.click(opener);
        await user.keyboard('{Escape}');
        expect(onClose).toHaveBeenCalledTimes(1);
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
        await vi.waitFor(() => expect(opener).toHaveFocus());
    });

    it('closes from the close button, which has an accessible name', async () => {
        const onClose = vi.fn();
        const user = userEvent.setup();
        render(<Harness onClose={onClose} />);
        await user.click(screen.getByRole('button', { name: 'Open it' }));
        await user.click(screen.getByRole('button', { name: 'Close' }));
        expect(onClose).toHaveBeenCalledTimes(1);
    });

    it('hides the page behind it from assistive technology while open', async () => {
        const user = userEvent.setup();
        render(<Harness />);
        await user.click(screen.getByRole('button', { name: 'Open it' }));
        expect(screen.queryByRole('button', { name: 'Open it' })).not.toBeInTheDocument();
        await user.keyboard('{Escape}');
        expect(screen.getByRole('button', { name: 'Open it' })).toBeInTheDocument();
    });

    it('supports the narrow size', () => {
        render(<Modal open onClose={() => {}} title="T" size="narrow">x</Modal>);
        expect(screen.getByRole('dialog')).toHaveClass('modal-content--narrow');
    });
});

describe('Modal focus return without an opener', () => {
    it('does not fail when the opener left the page while the dialog was open', async () => {
        function Gone() {
            const [open, setOpen] = useState(false);
            const [showOpener, setShowOpener] = useState(true);
            return (
                <>
                    {showOpener && <button onClick={() => setOpen(true)}>Open it</button>}
                    <Modal open={open} onClose={() => setOpen(false)} title="T">
                        <button onClick={() => setShowOpener(false)}>Remove opener</button>
                    </Modal>
                </>
            );
        }
        const user = userEvent.setup();
        render(<Gone />);
        await user.click(screen.getByRole('button', { name: 'Open it' }));
        await user.click(screen.getByRole('button', { name: 'Remove opener' }));
        await user.keyboard('{Escape}');
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });
});
