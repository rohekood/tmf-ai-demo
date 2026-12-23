import type { ReactNode } from 'react';
import { AlertCircle } from 'lucide-react';
import { errorMessage, isNotFound, isUnauthorized, stateClassName, type LoadError, type StateVariant } from './variants';
import './State.css';
import { Button } from '../button/Button';
import { useAuth } from '../../auth/context';

interface ErrorStateBaseProps {
    /** See `StateVariant`. */
    variant?: StateVariant;
    /** Optional "Retry" button, shown above `children`; outside the live region. */
    onRetry?: () => void;
    /** Optional recovery action, e.g. a "Back to ..." link. Rendered outside the live region. */
    children?: ReactNode;
}

/** A load failure or not-found: `subject` names what failed to load, e.g. "catalog". */
interface LoadErrorProps extends ErrorStateBaseProps {
    subject: string;
    /** The load error; when absent, or an HTTP 404, the state reads "<Subject> not found". */
    error?: LoadError | null;
    /** Treat an HTTP 404 as "not found" (default). Lists pass false: a 404 there is a failure. */
    mapNotFound?: boolean;
    message?: undefined;
}

/** A non-load failure (e.g. a failed save): the explicit `message` is shown as-is. */
interface MessageErrorProps extends ErrorStateBaseProps {
    message: string;
    subject?: undefined;
    error?: undefined;
    mapNotFound?: undefined;
}

export type ErrorStateProps = LoadErrorProps | MessageErrorProps;

export function ErrorState({ subject, error, message, mapNotFound = true, variant = 'page', onRetry, children }: ErrorStateProps) {
    // A real failure is announced assertively; "not found" is informational.
    const { enabled, loginWithRedirect } = useAuth();
    // The client already tried a token refresh and one login redirect before a 401 reaches the UI,
    // so offer the sign-in explicitly (only for load errors, and only when a provider can sign in).
    const canSignIn = enabled && message === undefined && isUnauthorized(error);
    const signIn = () => {
        const { pathname, search, hash } = window.location;
        loginWithRedirect({ appState: { returnTo: pathname + search + hash } }).catch((err: unknown) => {
            console.error('Error starting sign in', err);
        });
    };
    const role = message === undefined && isNotFound(error, mapNotFound) ? 'status' : 'alert';
    return (
        <div className={stateClassName('error', variant)}>
            {variant === 'page' && <AlertCircle size={48} className="state-error-icon" aria-hidden="true" />}
            <p role={role}>{message ?? errorMessage(subject, error, mapNotFound)}</p>
            {onRetry && (
                <Button variant="primary" onClick={onRetry}>
                    Retry
                </Button>
            )}
            {canSignIn && (
                <Button variant="primary" onClick={signIn}>
                    Sign in
                </Button>
            )}
            {children}
        </div>
    );
}
