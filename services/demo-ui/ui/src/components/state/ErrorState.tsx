import type { ReactNode } from 'react';
import { AlertCircle } from 'lucide-react';
import { errorMessage, isNotFound, stateClassName, type LoadError, type StateVariant } from './variants';
import './State.css';

interface ErrorStateBaseProps {
    /** `card` fills a list card; `page` fills a detail/edit page. */
    variant?: StateVariant;
    /** Optional recovery action, e.g. a "Back to ..." link. Rendered outside the live region. */
    children?: ReactNode;
}

/** A load failure or not-found: `subject` names what failed to load, e.g. "catalog". */
interface LoadErrorProps extends ErrorStateBaseProps {
    subject: string;
    /** The load error; when absent, or an HTTP 404, the state reads "<Subject> not found". */
    error?: LoadError | null;
    message?: undefined;
}

/** A non-load failure (e.g. a failed save): the explicit `message` is shown as-is. */
interface MessageErrorProps extends ErrorStateBaseProps {
    message: string;
    subject?: undefined;
    error?: undefined;
}

export type ErrorStateProps = LoadErrorProps | MessageErrorProps;

export function ErrorState({ subject, error, message, variant = 'page', children }: ErrorStateProps) {
    // A real failure is announced assertively; "not found" is informational.
    const role = message === undefined && isNotFound(error) ? 'status' : 'alert';
    return (
        <div className={stateClassName('error', variant)}>
            {variant === 'page' && <AlertCircle size={48} className="state-error-icon" aria-hidden="true" />}
            <p role={role}>{message ?? errorMessage(subject, error)}</p>
            {children}
        </div>
    );
}
