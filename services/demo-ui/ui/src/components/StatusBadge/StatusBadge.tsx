import type { ReactNode } from 'react';
import { toneFor, type BadgeTone } from './tones';
import './StatusBadge.css';

export interface StatusBadgeProps {
    /** The status or type value; selects the tone and is the default label. */
    status: string;
    /** Overrides the tone looked up from `status`. */
    tone?: BadgeTone;
    /** Overrides the label (e.g. to add an icon). */
    children?: ReactNode;
    /** Render the label in upper case (used for type chips). */
    uppercase?: boolean;
}

export function StatusBadge({ status, tone, children, uppercase = false }: StatusBadgeProps) {
    const resolved = tone ?? toneFor(status);
    const className = ['badge', `badge-${resolved}`, uppercase ? 'badge-upper' : 'badge-capitalize'].join(' ');
    return <span className={className}>{children ?? status}</span>;
}
