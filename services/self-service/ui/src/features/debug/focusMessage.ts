/** The element of a captured message under `root`; the id is CSS-escaped (ids are arbitrary strings). */
export function findMessageElement(root: ParentNode, id: string): HTMLElement | null {
    return root.querySelector<HTMLElement>(`[data-message-id="${CSS.escape(id)}"]`);
}
