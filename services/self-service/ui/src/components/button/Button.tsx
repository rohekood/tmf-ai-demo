import { forwardRef, type ButtonHTMLAttributes, type ReactNode } from 'react';
import { Link, type LinkProps } from 'react-router-dom';
import { Loader2 } from 'lucide-react';
import { buttonClassName, type ButtonStyleProps } from './buttonClassName';

export interface ButtonProps extends Omit<ButtonHTMLAttributes<HTMLButtonElement>, 'className'>, ButtonStyleProps {
    /**
     * Shows a spinner, sets `aria-busy` and disables the button, so an action in flight cannot be
     * triggered twice. The label stays.
     */
    loading?: boolean;
    /** Decorative leading icon (give it `aria-hidden`); replaced by the spinner while `loading`. */
    icon?: ReactNode;
}

/**
 * A `<button>` styled with the shared `.btn` classes. Native props (`onClick`, `aria-*`, `style`, ...) and
 * the ref are forwarded to the element.
 *
 * `type` defaults to `"button"`, not the native `"submit"`, so a button inside a `<form>` never submits it
 * by accident: pass `type="submit"` on the one that should.
 */
export const Button = forwardRef<HTMLButtonElement, ButtonProps>(function Button(
    { variant, size, block, className, loading = false, icon, type = 'button', disabled, children, ...rest },
    ref,
) {
    return (
        <button
            {...rest}
            ref={ref}
            type={type}
            className={buttonClassName({ variant, size, block, className })}
            disabled={disabled || loading}
            aria-busy={loading || undefined}
        >
            {loading ? <Loader2 className="spin" size={16} aria-hidden="true" /> : icon}
            {children}
        </button>
    );
});

export type ButtonLinkProps = Omit<LinkProps, 'className'> & ButtonStyleProps;

/** A react-router `<Link>` that looks like a `Button`; same variants and sizes. */
export const ButtonLink = forwardRef<HTMLAnchorElement, ButtonLinkProps>(function ButtonLink(
    { variant, size, block, className, ...rest },
    ref,
) {
    return <Link {...rest} ref={ref} className={buttonClassName({ variant, size, block, className })} />;
});
