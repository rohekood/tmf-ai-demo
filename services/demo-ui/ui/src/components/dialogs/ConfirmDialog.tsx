import type { ReactNode } from 'react';
import { Loader2 } from 'lucide-react';
import { Modal } from './Modal';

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
                <button type="button" className="btn btn-secondary" onClick={onCancel} disabled={busy}>
                    {cancelLabel}
                </button>
                <button
                    type="button"
                    className={`btn ${tone === 'danger' ? 'btn-danger' : 'btn-primary'}`}
                    onClick={onConfirm}
                    disabled={busy}
                >
                    {busy && <Loader2 className="spin" size={16} aria-hidden="true" />}
                    {confirmLabel}
                </button>
            </div>
        </Modal>
    );
}
