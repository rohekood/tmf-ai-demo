import type { ReactNode } from 'react';
import { AlertCircle } from 'lucide-react';
import { errorMessage, stateClassName, type StateVariant } from './variants';
import './State.css';

export interface ErrorStateProps {
    /** What failed to load, e.g. "catalog". */
    subject: string;
    /** The load error; when absent the state reads "<Subject> not found". */
    error?: { message: string } | null;
    /** Overrides the generated message (e.g. for a failed save). */
    message?: string;
    /** `card` fills a list card; `page` fills a detail/edit page. */
    variant?: StateVariant;
    /** Optional recovery action, e.g. a "Back to ..." link. */
    children?: ReactNode;
}

export function ErrorState({ subject, error, message, variant = 'page', children }: ErrorStateProps) {
    return (
        <div className={stateClassName('error', variant)} role="alert">
            {variant === 'page' && <AlertCircle size={48} className="state-error-icon" aria-hidden="true" />}
            <p>{message ?? errorMessage(subject, error)}</p>
            {children}
        </div>
    );
}
