import type { ReactNode } from 'react';
import { Link } from 'react-router-dom';
import { ArrowLeft } from 'lucide-react';
import './PageHeader.css';

/**
 * Standard page header: optional back link, title (the page's h1) with badges, subtitle and
 * right-aligned actions.
 *
 * Deliberately has no "centered" variant: OrderStatusPage and OrderConfirmationPage render a
 * centered, single-column status/celebration panel (no actions, no back link, a larger title on
 * the confirmation) that does not share the header's left-aligned two-column layout, so they keep
 * their own h1.page-title/.page-subtitle. Page forms put the header inside a `.form-page`
 * wrapper, which supplies the spacing between the header and the first card.
 */
export interface PageHeaderProps {
    /** The page title, rendered as the page's single h1. */
    title: string;
    /** Optional line under the title (plain text or a small inline node). */
    subtitle?: ReactNode;
    /** Badges shown beside the title, e.g. a <StatusBadge />. */
    badges?: ReactNode;
    /** Primary/secondary actions aligned to the right of the header. */
    actions?: ReactNode;
    /** Back link shown above the title. */
    backTo?: { to: string; label: string };
}

export function PageHeader({ title, subtitle, badges, actions, backTo }: PageHeaderProps) {
    return (
        <div className="page-header">
            <div className="page-header-content">
                {backTo && (
                    <Link to={backTo.to} className="back-link">
                        <ArrowLeft size={18} aria-hidden="true" />
                        <span>{backTo.label}</span>
                    </Link>
                )}
                <div className="page-header-title">
                    <h1 className="page-title">{title}</h1>
                    {badges}
                </div>
                {subtitle && <div className="page-subtitle">{subtitle}</div>}
            </div>
            {actions && <div className="page-actions">{actions}</div>}
        </div>
    );
}
