import { useId, type ReactNode } from 'react';
import { StatusBadge } from '../StatusBadge/StatusBadge';
import './DetailSection.css';

/**
 * A titled card on a detail page: header (title, optional count badge, optional actions) and a
 * body that falls back to an empty text.
 *
 * The title is an h2: the page's single h1 is the PageHeader's, so a section title directly under
 * it keeps the outline sequential (axe `heading-order`). Anything nested inside a section that
 * needs its own heading must use h3.
 */
export interface DetailSectionProps {
    title: string;
    /** Decorative icon before the title (give it `aria-hidden`). */
    icon?: ReactNode;
    /** Number of items; renders a count badge beside the title. */
    count?: number;
    /**
     * Noun shown after the count (`2 Prices`). Without it the badge shows the bare number and a
     * visually hidden "items", so a screen reader never hears just "3".
     */
    countLabel?: string;
    /** Header actions, right-aligned (use the shared `Button`). */
    actions?: ReactNode;
    /** Shown instead of the children when the section is empty. No text means no fallback. */
    emptyText?: string;
    /** Whether the section is empty. Defaults to `count === 0`. */
    isEmpty?: boolean;
    /** Extra class on the card (spacing hooks such as `mt-4`). */
    className?: string;
    children?: ReactNode;
}

export function DetailSection({
    title,
    icon,
    count,
    countLabel,
    actions,
    emptyText,
    isEmpty = count === 0,
    className,
    children,
}: DetailSectionProps) {
    const titleId = useId();
    return (
        <section className={['card', 'detail-section', className].filter(Boolean).join(' ')} aria-labelledby={titleId}>
            <div className="detail-section__header">
                <h2 id={titleId} className="detail-section__title">
                    {icon}
                    <span>{title}</span>
                </h2>
                {count !== undefined && (
                    <StatusBadge status="count" tone="neutral">
                        {count}
                        {countLabel ? ` ${countLabel}` : <span className="sr-only"> items</span>}
                    </StatusBadge>
                )}
                {actions && <div className="detail-section__actions">{actions}</div>}
            </div>
            {isEmpty && emptyText !== undefined ? <p className="empty-text">{emptyText}</p> : children}
        </section>
    );
}
