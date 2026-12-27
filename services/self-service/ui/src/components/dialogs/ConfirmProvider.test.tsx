import { useState } from 'react';
import { render, screen, waitFor, within } from '@testing-library/react';
import userEvent from '@testing-library/user-event';
import { describe, it, expect, vi } from 'vitest';
import { useConfirm } from './Confirm';
import { ConfirmProvider } from './ConfirmProvider';

function Probe({ onResult }: { onResult: (v: boolean) => void }) {
    const confirmAction = useConfirm();
    return (
        <button
            onClick={async () => onResult(await confirmAction({ title: 'Delete it', message: 'Sure?', confirmLabel: 'Yes, delete', tone: 'danger' }))}
        >
            Ask
        </button>
    );
}

const setup = () => {
    const onResult = vi.fn();
    render(<ConfirmProvider><Probe onResult={onResult} /></ConfirmProvider>);
    return { onResult, ask: () => userEvent.click(screen.getByRole('button', { name: 'Ask' })) };
};

describe('useConfirm / ConfirmProvider', () => {
    it('throws a descriptive error outside a provider', () => {
        const spy = vi.spyOn(console, 'error').mockImplementation(() => {});
        expect(() => render(<Probe onResult={() => {}} />)).toThrow('useConfirm must be used within a ConfirmProvider');
        spy.mockRestore();
    });

    it('shows no dialog until asked, then the requested title, message and label', async () => {
        const { ask } = setup();
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
        await ask();
        const dialog = screen.getByRole('dialog', { name: 'Delete it' });
        expect(dialog).toHaveAccessibleDescription('Sure?');
        expect(within(dialog).getByRole('button', { name: 'Yes, delete' })).toHaveClass('btn-danger');
    });

    it('resolves true when confirmed and closes the dialog', async () => {
        const { ask, onResult } = setup();
        await ask();
        await userEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));
        await waitFor(() => expect(onResult).toHaveBeenCalledWith(true));
        expect(onResult).toHaveBeenCalledTimes(1);
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });

    it('resolves false on Cancel', async () => {
        const { ask, onResult } = setup();
        await ask();
        await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
        await waitFor(() => expect(onResult).toHaveBeenCalledWith(false));
        expect(screen.queryByRole('dialog')).not.toBeInTheDocument();
    });

    it('resolves false on Escape and returns focus to the button that asked', async () => {
        const { ask, onResult } = setup();
        await ask();
        await userEvent.keyboard('{Escape}');
        await waitFor(() => expect(onResult).toHaveBeenCalledWith(false));
        await waitFor(() => expect(screen.getByRole('button', { name: 'Ask' })).toHaveFocus());
    });

    it('can be asked again after an answer', async () => {
        const { ask, onResult } = setup();
        await ask();
        await userEvent.click(screen.getByRole('button', { name: 'Cancel' }));
        await waitFor(() => expect(onResult).toHaveBeenCalledTimes(1));
        await ask();
        await userEvent.click(screen.getByRole('button', { name: 'Yes, delete' }));
        await waitFor(() => expect(onResult).toHaveBeenLastCalledWith(true));
    });

    it('resolves an unanswered request false when a second one replaces it', async () => {
        const results: string[] = [];
        function Twice() {
            const confirmAction = useConfirm();
            return (
                <>
                    <button onClick={async () => results.push(`first:${await confirmAction({ title: 'One', message: 'a' })}`)}>First</button>
                    <button onClick={async () => results.push(`second:${await confirmAction({ title: 'Two', message: 'b' })}`)}>Second</button>
                </>
            );
        }
        render(<ConfirmProvider><Twice /></ConfirmProvider>);
        // The first dialog is modal, so open the second request through the DOM like a keyboard shortcut would.
        screen.getByRole('button', { name: 'First' }).click();
        await screen.findByRole('dialog', { name: 'One' });
        screen.getByRole('button', { name: 'Second', hidden: true }).click();
        await screen.findByRole('dialog', { name: 'Two' });
        await waitFor(() => expect(results).toEqual(['first:false']));
        await userEvent.click(screen.getByRole('button', { name: 'Confirm' }));
        await waitFor(() => expect(results).toEqual(['first:false', 'second:true']));
    });

    it('resolves a pending request false when the provider unmounts', async () => {
        const onResult = vi.fn();
        function Host() {
            const [shown, setShown] = useState(true);
            return (
                <>
                    <button onClick={() => setShown(false)}>Unmount</button>
                    {shown && <ConfirmProvider><Probe onResult={onResult} /></ConfirmProvider>}
                </>
            );
        }
        render(<Host />);
        await userEvent.click(screen.getByRole('button', { name: 'Ask' }));
        screen.getByRole('button', { name: 'Unmount', hidden: true }).click();
        await waitFor(() => expect(onResult).toHaveBeenCalledWith(false));
    });
});
