/**
 * `icon` and `icon-danger` are square, borderless icon-only buttons (`.btn-icon`); `icon-outline` and
 * `icon-outline-danger` are the smaller bordered squares; the rest are the labelled `.btn` variants.
 * All the styling lives in the `.btn*` rules of `src/index.css`.
 */
export type ButtonVariant =
    | 'primary' | 'secondary' | 'ghost' | 'success' | 'danger' | 'link'
    | 'icon' | 'icon-danger' | 'icon-outline' | 'icon-outline-danger';
/** `md` is the default size. Icon variants have a fixed size and ignore `size` and `block`. */
export type ButtonSize = 'sm' | 'md' | 'lg';

export interface ButtonStyleProps {
    variant?: ButtonVariant;
    size?: ButtonSize;
    /** Full width of the container. */
    block?: boolean;
    className?: string;
}

/**
 * The class list for a button-looking element. `Button` and `ButtonLink` use it; call it directly
 * only for an element that is neither (for example an external `<a href>` styled as a button).
 */
export function buttonClassName({ variant = 'primary', size = 'md', block = false, className }: ButtonStyleProps = {}): string {
    const classes = variant === 'icon' ? ['btn-icon']
        : variant === 'icon-danger' ? ['btn-icon', 'btn-icon--danger']
            : variant === 'icon-outline' ? ['btn-icon', 'btn-icon--outline']
                : variant === 'icon-outline-danger' ? ['btn-icon', 'btn-icon--outline', 'btn-icon--outline-danger']
                    : ['btn', `btn-${variant}`, ...(size === 'md' ? [] : [`btn--${size}`]), ...(block ? ['btn--block'] : [])];
    if (className) classes.push(className);
    return classes.join(' ');
}
