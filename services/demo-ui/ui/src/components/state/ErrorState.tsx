import { useId, useState, type ReactNode } from 'react';
import { AlertCircle } from 'lucide-react';
import { errorMessage, isNotFound, isUnauthorized, stateClassName, type LoadError, type SignInUnavailableReason, type StateVariant } from './variants';
import { useAuth } from '../../auth/context';
import './State.css';
import { Button } from '../button/Button';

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

/**
 * The auth context is read only for a 401 load error (see `UnauthorizedState`), so the shell-less root
 * and route error pages, which render a plain `message`, never depend on the auth provider.
 */
export function ErrorState(props: ErrorStateProps) {
    if (props.message === undefined && isUnauthorized(props.error)) return <UnauthorizedState {...props} />;
    return <ErrorView {...props} />;
}

/**
 * A 401 load error. Auth state decides the wording and the button, not whether the caller passed a
 * handler: every page gets "Please sign in again" plus a Sign in button while auth is enabled, and the
 * "sign-in unavailable" copy only when auth is actually disabled.
 * Sign in is user-initiated, so it calls loginWithRedirect directly and deliberately bypasses the
 * API client's 30s automatic-redirect cooldown (which only guards against automatic redirect loops).
 */
function UnauthorizedState(props: ErrorStateProps) {
    const { enabled, disabledReason, loginWithRedirect } = useAuth();
    const [signInFailed, setSignInFailed] = useState(false);
    const signIn = () => {
        const { pathname, search, hash } = window.location;
        setSignInFailed(false);
        loginWithRedirect({ appState: { returnTo: pathname + search + hash } }).catch((err: unknown) => {
            console.error('Error starting sign in', err);
            setSignInFailed(true);
        });
    };
    return <ErrorView {...props} canSignIn={enabled} onSignIn={signIn} signInFailed={signInFailed} disabledReason={disabledReason} />;
}

function ErrorView({ subject, error, message, mapNotFound = true, variant = 'page', onRetry, children, canSignIn = false, onSignIn, signInFailed = false, disabledReason }: ErrorStateProps & { canSignIn?: boolean; onSignIn?: () => void; signInFailed?: boolean; disabledReason?: SignInUnavailableReason }) {
    const signInErrorId = useId();
    // A real failure is announced assertively; "not found" is informational.
    const role = message === undefined && isNotFound(error, mapNotFound) ? 'status' : 'alert';
    return (
        <div className={stateClassName('error', variant)}>
            {variant === 'page' && <AlertCircle size={48} className="state-error-icon" aria-hidden="true" />}
            <p role={role}>{message ?? errorMessage(subject, error, mapNotFound, canSignIn, disabledReason)}</p>
            {onRetry && (
                <Button variant="primary" onClick={onRetry}>
                    Retry
                </Button>
            )}
            {canSignIn && (
                <Button variant="primary" onClick={onSignIn} aria-describedby={signInFailed ? signInErrorId : undefined}>
                    Sign in
                </Button>
            )}
            {signInFailed && <div id={signInErrorId} role="alert" className="alert alert-danger">Could not start sign in. Please try again.</div>}
            {children}
        </div>
    );
}
