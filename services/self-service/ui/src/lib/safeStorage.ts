/**
 * A sessionStorage-backed string item that never throws. sessionStorage can be unusable (Safari private
 * mode, blocked storage, quota exceeded): even reading `window.sessionStorage` may throw. When a read or
 * write fails the value is kept in an in-memory copy, so the feature still works for the life of the page
 * (it is lost on reload, which is never more persistence than sessionStorage gave). `memoryOnly` is true
 * while storage cannot be trusted as the source of truth (a write or remove failed); a later successful
 * write or remove hands authority back to storage.
 *
 * Same fallback model as the cart id in features/ordering/storage.ts, which also documents its accepted
 * edge cases. sessionStorage is per tab, so there is no cross-tab drift to worry about here.
 */
export type SafeSessionItem = {
    get: () => string | null;
    set: (value: string) => void;
    remove: () => void;
};

export function safeSessionItem(key: string): SafeSessionItem {
    let memory: string | null = null;
    let memoryOnly = false;
    return {
        get() {
            if (memoryOnly) return memory;
            try {
                return window.sessionStorage.getItem(key);
            } catch {
                return memory;
            }
        },
        set(value) {
            memory = value;
            try {
                window.sessionStorage.setItem(key, value);
                memoryOnly = false;
            } catch {
                memoryOnly = true;
            }
        },
        remove() {
            memory = null;
            try {
                window.sessionStorage.removeItem(key);
                memoryOnly = false;
            } catch {
                memoryOnly = true;
            }
        },
    };
}
