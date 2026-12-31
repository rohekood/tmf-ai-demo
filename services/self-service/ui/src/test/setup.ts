import '@testing-library/jest-dom/vitest'

// Node 25+ ships a built-in Web Storage global that, without
// --localstorage-file, is undefined and shadows jsdom's implementation.
// Restore jsdom's storages so tests behave the same on every Node version.
// Vitest exposes the active JSDOM instance as `globalThis.jsdom`.
// Guarded so a non-jsdom vitest project does not throw in setup.
const jsdomWindow = (globalThis as unknown as { jsdom?: { window?: Window } }).jsdom?.window
for (const name of ['localStorage', 'sessionStorage'] as const) {
    if (jsdomWindow && globalThis[name] === undefined) {
        Object.defineProperty(globalThis, name, {
            configurable: true,
            value: jsdomWindow[name],
        })
    }
}

// jsdom has no matchMedia. Default to "no query matches" (a mobile-first, no-listener stub) so
// components that subscribe to media queries mount; tests override it per case.
if (typeof window !== 'undefined' && !window.matchMedia) {
    Object.defineProperty(window, 'matchMedia', {
        configurable: true,
        writable: true,
        value: (query: string) => ({
            matches: false,
            media: query,
            onchange: null,
            addEventListener: () => {},
            removeEventListener: () => {},
            addListener: () => {},
            removeListener: () => {},
            dispatchEvent: () => false,
        }),
    })
}
