/**
 * Human-readable name of a list row for use in accessible names such as
 * `Edit ${rowName(...)}`. A missing or blank name falls back to the kind and
 * id (`party 123`) so the label is never a bare `Edit`, `Edit undefined`, or
 * identical across rows.
 */
export function rowName(
    name: string | null | undefined,
    kind: string,
    id: string | null | undefined,
): string {
    const trimmed = name?.trim();
    if (trimmed) return trimmed;
    return id ? `${kind} ${id}` : kind;
}
