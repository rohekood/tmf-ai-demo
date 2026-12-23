import { useState } from 'react';
import type { Meta, StoryObj } from '@storybook/react-vite';
import { expect, fn, userEvent, waitFor, within } from 'storybook/test';
import { FormField } from '../form/FormField';
import { Modal } from './Modal';
import { ConfirmDialog } from './ConfirmDialog';
import { ConfirmProvider } from './ConfirmProvider';
import { useConfirm } from './Confirm';
import { Button } from '../button/Button';

const meta = {
    title: 'Components/Dialogs',
    tags: ['autodocs'],
} satisfies Meta;

export default meta;
type Story = StoryObj<typeof meta>;

export const ModalWithForm: Story = {
    render: () => (
        <Modal open onClose={() => {}} title="Log Interaction">
            <form className="form-grid">
                <FormField label="Type" htmlFor="s-type"><input id="s-type" /></FormField>
                <FormField label="Channel" htmlFor="s-ch"><input id="s-ch" /></FormField>
            </form>
            <div className="modal-actions">
                <Button variant="secondary">Cancel</Button>
                <Button variant="primary">Log Interaction</Button>
            </div>
        </Modal>
    ),
};

export const ModalWithError: Story = {
    render: () => (
        <Modal open onClose={() => {}} title="Log Interaction">
            <p className="modal-error" role="alert">Interaction store unavailable</p>
            <div className="modal-actions">
                <Button variant="secondary">Cancel</Button>
                <Button variant="primary">Log Interaction</Button>
            </div>
        </Modal>
    ),
};

export const ConfirmDefault: Story = {
    render: () => (
        <ConfirmDialog open title="Publish catalog" message="Publish this catalog to all channels?"
            confirmLabel="Publish" onConfirm={() => {}} onCancel={() => {}} />
    ),
};

export const ConfirmDestructive: Story = {
    render: () => (
        <ConfirmDialog open tone="danger" title="Delete customer"
            message={'Are you sure you want to delete customer "Zed Communications"?'}
            confirmLabel="Delete" onConfirm={() => {}} onCancel={() => {}} />
    ),
};

// Initial focus (WAI-ARIA APG alertdialog): the primary action for a default confirmation, the least
// destructive action (Cancel) for a danger one. Enter activates whichever button holds focus.
export const ConfirmDefaultFocus: Story = {
    args: { onConfirm: fn(), onCancel: fn() },
    render: (args) => (
        <ConfirmDialog open title="Publish catalog" message="Publish this catalog to all channels?"
            confirmLabel="Publish" onConfirm={args.onConfirm as () => void} onCancel={args.onCancel as () => void} />
    ),
    play: async ({ canvasElement, args }) => {
        const body = within(canvasElement.ownerDocument.body);
        await waitFor(() => expect(body.getByRole('button', { name: 'Publish' })).toHaveFocus());
        await userEvent.keyboard('{Enter}');
        await expect(args.onConfirm).toHaveBeenCalledTimes(1);
        await expect(args.onCancel).not.toHaveBeenCalled();
    },
};

export const ConfirmDangerFocus: Story = {
    args: { onConfirm: fn(), onCancel: fn() },
    render: (args) => (
        <ConfirmDialog open tone="danger" title="Delete customer" message="This cannot be undone."
            confirmLabel="Delete" onConfirm={args.onConfirm as () => void} onCancel={args.onCancel as () => void} />
    ),
    play: async ({ canvasElement, args }) => {
        const body = within(canvasElement.ownerDocument.body);
        await waitFor(() => expect(body.getByRole('button', { name: 'Cancel' })).toHaveFocus());
        await userEvent.keyboard('{Enter}');
        await expect(args.onCancel).toHaveBeenCalledTimes(1);
        await expect(args.onConfirm).not.toHaveBeenCalled();
        await userEvent.keyboard('{Escape}');
        await expect(args.onCancel).toHaveBeenCalledTimes(2);
        await expect(args.onConfirm).not.toHaveBeenCalled();
    },
};

export const ConfirmBusy: Story = {
    render: () => (
        <ConfirmDialog open busy tone="danger" title="Delete customer" message="Deleting..."
            confirmLabel="Delete" onConfirm={() => {}} onCancel={() => {}} />
    ),
};

function UseConfirmDemo() {
    const confirmAction = useConfirm();
    const [answer, setAnswer] = useState('not asked');
    return (
        <div>
            <Button
                variant="danger"
                onClick={async () => {
                    const ok = await confirmAction({ title: 'Delete item', message: 'This cannot be undone.', confirmLabel: 'Delete', tone: 'danger' });
                    setAnswer(ok ? 'confirmed' : 'cancelled');
                }}
            >
                Delete item
            </Button>
            <p>Answer: <span data-testid="answer">{answer}</span></p>
        </div>
    );
}

export const UseConfirmHook: Story = {
    render: () => <ConfirmProvider><UseConfirmDemo /></ConfirmProvider>,
    play: async ({ canvasElement }) => {
        const body = within(canvasElement.ownerDocument.body);
        await userEvent.click(body.getByRole('button', { name: 'Delete item' }));
        await userEvent.keyboard('{Escape}');
        await expect(await body.findByText('cancelled')).toBeInTheDocument();
        await expect(body.getByRole('button', { name: 'Delete item' })).toHaveFocus();
    },
};
