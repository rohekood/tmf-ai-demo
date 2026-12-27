import { useRef, type ReactNode, type RefObject } from 'react';
import * as Dialog from '@radix-ui/react-dialog';
import { X } from 'lucide-react';
import './Modal.css';

export interface ModalProps {
    open: boolean;
    /** Called for Escape, a click on the backdrop and the close button. */
    onClose: () => void;
    /** Accessible name of the dialog (aria-labelledby points at it) and its visible heading. */
    title: string;
    /** Optional text announced as the dialog description (aria-describedby). */
    description?: ReactNode;
    children?: ReactNode;
    /** `narrow` suits a confirmation, `wide` a form. */
    size?: 'narrow' | 'wide';
    /**
     * Element inside the dialog to focus when it opens. Without it Radix focuses the first focusable
     * element, which is the header Close button.
     */
    initialFocusRef?: RefObject<HTMLElement | null>;
}

/**
 * Modal dialog on @radix-ui/react-dialog (already a dependency; see the decision on task
 * ui-component-confirm-dialog): role=dialog + aria-modal, aria-labelledby the title, focus moves
 * into the dialog and is trapped, Escape closes, the rest of the page is hidden from assistive
 * technology and focus returns to the element that had it before the dialog opened. Radix only
 * restores focus to a <Dialog.Trigger>, and this Modal is opened by app state (a confirm promise,
 * a page flag) rather than a trigger, so the opener is remembered here.
 */
export function Modal({ open, onClose, title, description, children, size = 'wide', initialFocusRef }: ModalProps) {
    const openerRef = useRef<HTMLElement>(document.body);
    return (
        // Controlled and without a Trigger, Radix only ever reports a close request (Escape, backdrop, Close).
        <Dialog.Root open={open} onOpenChange={() => onClose()}>
            <Dialog.Portal>
                <Dialog.Overlay className="modal-overlay" />
                <Dialog.Content
                    className={`modal-content modal-content--${size}`}
                    // Runs before focus moves into the dialog, so activeElement is still the opener.
                    onOpenAutoFocus={(event) => {
                        openerRef.current = document.activeElement as HTMLElement;
                        const target = initialFocusRef?.current;
                        if (target) {
                            event.preventDefault(); // replace Radix's default (the Close button)
                            target.focus();
                        }
                    }}
                    onCloseAutoFocus={(event) => {
                        event.preventDefault(); // Radix would focus a trigger, which there is none of
                        if (openerRef.current.isConnected) openerRef.current.focus();
                    }}
                    // Radix warns when there is no description; without one, opt out explicitly.
                    {...(description === undefined ? { 'aria-describedby': undefined } : {})}
                >
                    <div className="modal-header">
                        <Dialog.Title className="modal-title">{title}</Dialog.Title>
                        <Dialog.Close className="modal-close" aria-label="Close">
                            <X size={20} aria-hidden="true" />
                        </Dialog.Close>
                    </div>
                    {description !== undefined && (
                        <Dialog.Description className="modal-description">{description}</Dialog.Description>
                    )}
                    {children}
                </Dialog.Content>
            </Dialog.Portal>
        </Dialog.Root>
    );
}
