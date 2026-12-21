export type StateVariant = 'card' | 'page';

export const SPINNER_SIZE: Record<StateVariant, number> = { card: 24, page: 32 };

export function stateClassName(kind: 'loading' | 'error', variant: StateVariant): string {
    return ['card', 'state', `state-${kind}`, `state-${variant}`].join(' ');
}

/** "Failed to load <subject>: <reason>" or, with no error, "<Subject> not found". */
export function errorMessage(subject: string, error?: { message: string } | null): string {
    if (error) return `Failed to load ${subject}: ${error.message}`;
    return `${subject.charAt(0).toUpperCase()}${subject.slice(1)} not found`;
}
