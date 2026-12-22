import { cloneElement, type ReactElement, type ReactNode } from 'react';

interface FormFieldProps {
    /** Visible label text. */
    label: ReactNode;
    /** `id` of the control inside; the label points at it. The control must carry this id itself. */
    htmlFor: string;
    /** Optional help text shown under the control and announced with it (`aria-describedby`). */
    hint?: ReactNode;
    /** Optional validation message shown under the control; announced as an alert and marks the control invalid. */
    error?: ReactNode;
    /** Shows a visual "*" marker. Decorative only: set `required` / `aria-required` on the control itself. */
    required?: boolean;
    /** Span every column of the surrounding `.form-grid`. */
    full?: boolean;
    /** Extra class names for the wrapper (e.g. a spacing utility). */
    className?: string;
    /** The single control (input, select, textarea or DateInput) the label belongs to. */
    children: ReactElement<{ 'aria-describedby'?: string; 'aria-invalid'?: boolean }>;
}

/**
 * One labelled form control with an optional hint and error slot.
 *
 * The label is associated through `htmlFor`/`id`. The hint (`<htmlFor>-hint`) and the error
 * (`<htmlFor>-error`) ids are appended to the control's own `aria-describedby`, and an error also
 * sets `aria-invalid`, so assistive technology reads them with the control.
 */
export function FormField({ label, htmlFor, hint, error, required, full, className: extraClass, children }: FormFieldProps) {
    const hasHint = Boolean(hint);
    const hasError = Boolean(error);
    const hintId = `${htmlFor}-hint`;
    const errorId = `${htmlFor}-error`;
    const describedBy = [children.props['aria-describedby'], hasHint ? hintId : undefined, hasError ? errorId : undefined]
        .filter(Boolean)
        .join(' ');
    const control = cloneElement(children, {
        ...(describedBy ? { 'aria-describedby': describedBy } : {}),
        ...(hasError ? { 'aria-invalid': true } : {}),
    });
    const className = ['form-field', full && 'form-field--full', extraClass].filter(Boolean).join(' ');
    return (
        <div className={className}>
            <label htmlFor={htmlFor}>
                {label}
                {required && <span aria-hidden="true"> *</span>}
            </label>
            {control}
            {hasHint && (
                <span id={hintId} className="field-hint">
                    {hint}
                </span>
            )}
            {hasError && (
                <span id={errorId} className="field-error" role="alert">
                    {error}
                </span>
            )}
        </div>
    );
}
