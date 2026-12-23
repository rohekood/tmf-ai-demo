import type { ReactNode } from 'react';
import { AlertCircle } from 'lucide-react';
import { errorMessage, isNotFound, isUnauthorized, stateClassName, type LoadError, type SignInUnavailableReason, type StateVariant } from './variants';
import './State.css';
import { Button } from '../button/Button';

interface ErrorStateBaseProps {
    /** See `StateVariant`. */
    variant?: StateVariant;
    /** Optional "Retry" button, shown above `children`; outside the live region. */
    onRetry?: () => void;
    /**
     * Optional "Sign in" button, shown (above `children`) only for an HTTP 401 load error. Kept a
     * callback, not `useAuth`, so the shell-less root error page does not depend on the auth provider.
     * Without it (e.g. auth is disabled) a 401 reads as "not signed in" and points to an administrator.
     *
     * A host that wires this to `loginWithRedirect` starts the login directly, deliberately bypassing
     * the API client's 30s automatic-redirect cooldown: that cooldown only stops automatic redirect
     * loops, while this is a user-initiated click, which must always act.
     */
    onSignIn?: () => void;
    /** Why sign-in is unavailable (auth disabled); only used to word a 401 when no `onSignIn` is given. */
    signInUnavailableReason?: SignInUnavailableReason;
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

export function ErrorState({ subject, error, message, mapNotFound = true, variant = 'page', onRetry, onSignIn, signInUnavailableReason, children }: ErrorStateProps) {
    // A real failure is announced assertively; "not found" is informational.
    // Only a 401 load error can be fixed by signing in.
    const canSignIn = onSignIn !== undefined && message === undefined && isUnauthorized(error);
    const role = message === undefined && isNotFound(error, mapNotFound) ? 'status' : 'alert';
    return (
        <div className={stateClassName('error', variant)}>
            {variant === 'page' && <AlertCircle size={48} className="state-error-icon" aria-hidden="true" />}
            <p role={role}>{message ?? errorMessage(subject, error, mapNotFound, canSignIn, signInUnavailableReason)}</p>
            {onRetry && (
                <Button variant="primary" onClick={onRetry}>
                    Retry
                </Button>
            )}
            {canSignIn && (
                <Button variant="primary" onClick={onSignIn}>
                    Sign in
                </Button>
            )}
            {children}
        </div>
    );
}
