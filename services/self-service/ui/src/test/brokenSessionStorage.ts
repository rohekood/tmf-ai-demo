/**
 * Make window.sessionStorage unusable in a test. jsdom's Storage treats an own property assignment as a
 * stored item, so vi.spyOn(sessionStorage, ...) does not work: swap the whole property instead.
 * Returns a restore function.
 *
 * - 'methods': the Storage object exists but getItem/setItem/removeItem all throw (quota / disabled).
 * - 'access': reading window.sessionStorage itself throws (blocked storage, Safari private mode).
 */
export function breakSessionStorage(mode: 'methods' | 'access' = 'methods'): () => void {
    const original = Object.getOwnPropertyDescriptor(window, 'sessionStorage');
    const boom = (): never => {
        throw new DOMException('denied', 'SecurityError');
    };
    Object.defineProperty(window, 'sessionStorage', {
        configurable: true,
        get: mode === 'access' ? boom : () => ({ getItem: boom, setItem: boom, removeItem: boom, clear: boom, key: boom, length: 0 }),
    });
    return () => {
        if (original) Object.defineProperty(window, 'sessionStorage', original);
        else delete (window as unknown as Record<string, unknown>).sessionStorage;
    };
}
