import { useRef, type ReactNode } from 'react';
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
    const cancelRef = useRef<HTMLButtonElement>(null);
    const confirmRef = useRef<HTMLButtonElement>(null);
    // WAI-ARIA APG (alertdialog): initial focus goes to the least destructive action, so an Enter or
    // Space pressed right after the dialog opens cannot confirm a deletion. A non-destructive confirmation
    // starts on its primary action instead.
    const initialFocusRef = tone === 'danger' ? cancelRef : confirmRef;
    return (
        <Modal open={open} onClose={onCancel} title={title} description={message} size="narrow" initialFocusRef={initialFocusRef}>
            <div className="modal-actions">
                <Button ref={cancelRef} variant="secondary" onClick={onCancel} disabled={busy}>
                    {cancelLabel}
                </Button>
                <Button ref={confirmRef} variant={tone === 'danger' ? 'danger' : 'primary'} onClick={onConfirm} loading={busy}>
                    {confirmLabel}
                </Button>
            </div>
        </Modal>
    );
}
