import type { ReactNode } from 'react';
import { Modal } from './Modal';
import { Button } from '../button/Button';

export interface ConfirmDialogProps {
    open: boolean;
    title: string;
    message: ReactNode;
    confirmLabel?: string;
    cancelLabel?: string;
    /** `danger` styles the confirm button as destructive. */
    tone?: 'default' | 'danger';
    /** Disables both buttons and shows a spinner while the confirmed action runs. */
    busy?: boolean;
    onConfirm: () => void;
    /** Cancel button, Escape, backdrop click and the close button. */
    onCancel: () => void;
}

export function ConfirmDialog({
    open, title, message, confirmLabel = 'Confirm', cancelLabel = 'Cancel',
    tone = 'default', busy = false, onConfirm, onCancel,
}: ConfirmDialogProps) {
    return (
        <Modal open={open} onClose={onCancel} title={title} description={message} size="narrow">
            <div className="modal-actions">
                <Button variant="secondary" onClick={onCancel} disabled={busy}>
                    {cancelLabel}
                </Button>
                <Button variant={tone === 'danger' ? 'danger' : 'primary'} onClick={onConfirm} loading={busy}>
                    {confirmLabel}
                </Button>
            </div>
        </Modal>
    );
}
