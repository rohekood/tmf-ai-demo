import { StrictMode, Suspense, startTransition, useEffect, useState } from 'react';
import { render, waitFor, act } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach, afterEach } from 'vitest';
import { AuthTokenSync } from './AuthTokenSync';
import * as clientApi from '../../api/client';

const mockGetAccessTokenSilently = vi.fn();
const mockLoginWithRedirect = vi.fn();
const mockUseAuth = vi.fn();

vi.mock('../../auth/context', () => ({
    useAuth: () => mockUseAuth(),
}));

const holdSpy = vi.spyOn(clientApi, 'holdRequestsUntilAuthReady');
const setAuthTokenSpy = vi.spyOn(clientApi, 'setAuthToken');
const markReadySpy = vi.spyOn(clientApi, 'markAuthReady');
const configureSpy = vi.spyOn(clientApi, 'configureAuthBridge');

const auth = (over: Record<string, unknown> = {}) => ({
    isAuthenticated: true,
    isLoading: false,
    getAccessTokenSilently: mockGetAccessTokenSilently,
    loginWithRedirect: mockLoginWithRedirect,
    ...over,
});

describe('AuthTokenSync', () => {
    afterEach(() => vi.useRealTimers());
    beforeEach(() => {
        vi.clearAllMocks();
        clientApi.markAuthReady();
        clientApi.resetAuthTimeout();
        clientApi.setAuthToken(null);
        clientApi.configureAuthBridge(null);
        vi.clearAllMocks();
    });

    it('sets auth token when authenticated', async () => {
        mockUseAuth.mockReturnValue(auth());
        mockGetAccessTokenSilently.mockResolvedValue('fake-token');

        render(<AuthTokenSync />);

        await waitFor(() => {
            expect(mockGetAccessTokenSilently).toHaveBeenCalled();
            expect(setAuthTokenSpy).toHaveBeenCalledWith('fake-token');
            expect(markReadySpy).toHaveBeenCalled();
        });
    });

    it('clears auth token when not authenticated and releases held requests', async () => {
        mockUseAuth.mockReturnValue(auth({ isAuthenticated: false }));

        render(<AuthTokenSync />);

        await waitFor(() => {
            expect(setAuthTokenSpy).toHaveBeenCalledWith(null);
            expect(markReadySpy).toHaveBeenCalled();
        });
    });

    it('keeps holding requests while the session is still loading', async () => {
        mockUseAuth.mockReturnValue(auth({ isLoading: true, isAuthenticated: false }));
        render(<AuthTokenSync />);
        await act(async () => {});
        expect(markReadySpy).not.toHaveBeenCalled();
        expect(setAuthTokenSpy).not.toHaveBeenCalled();
    });

    it('holds requests until the token resolves (no unauthenticated call in between)', async () => {
        let resolve!: (t: string) => void;
        mockGetAccessTokenSilently.mockReturnValue(new Promise<string>((r) => (resolve = r)));
        mockUseAuth.mockReturnValue(auth());
        render(<AuthTokenSync />);
        await act(async () => {});
        expect(markReadySpy).not.toHaveBeenCalled();
        await act(async () => resolve('t'));
        expect(markReadySpy).toHaveBeenCalled();
    });

    it('holds requests in the commit that turns authenticated, before any passive effect runs', async () => {
        mockGetAccessTokenSilently.mockReturnValue(new Promise<string>(() => {}));
        mockUseAuth.mockReturnValue(auth({ isAuthenticated: false }));
        let heldAtSiblingEffect = -1;
        const Sibling = () => {
            // A passive effect of a component rendered before AuthTokenSync runs before
            // AuthTokenSync's own passive effects: where a component fires its request.
            useEffect(() => {
                heldAtSiblingEffect = holdSpy.mock.calls.length;
            });
            return null;
        };
        const tree = () => (
            <>
                <Sibling />
                <AuthTokenSync />
            </>
        );
        const { rerender } = render(tree());
        await act(async () => {});
        holdSpy.mockClear();
        mockUseAuth.mockReturnValue(auth({ isAuthenticated: true }));
        rerender(tree());
        expect(heldAtSiblingEffect).toBe(1);
    });

    it('does not change client state in a render that is discarded (suspended transition)', async () => {
        vi.useFakeTimers();
        const noteSpy = vi.spyOn(clientApi, 'noteAuthState');
        mockUseAuth.mockReturnValue(auth({ isAuthenticated: false }));
        mockGetAccessTokenSilently.mockReturnValue(new Promise<string>(() => {}));
        const blocker = new Promise<void>(() => {});
        const Suspender = ({ n }: { n: number }) => {
            if (n === 1) throw blocker;
            return null;
        };
        let setN!: (n: number) => void;
        const App = () => {
            const [n, set] = useState(0);
            setN = set;
            return (
                <Suspense fallback={null}>
                    <AuthTokenSync />
                    <Suspender n={n} />
                </Suspense>
            );
        };
        render(<App />);
        await act(async () => {});
        holdSpy.mockClear();
        noteSpy.mockClear();
        // This render reads an authenticated session but suspends inside a transition,
        // so React discards it: nothing may leak into the client (no gate, no state).
        mockUseAuth.mockReturnValue(auth({ isAuthenticated: true }));
        await act(async () => startTransition(() => setN(1)));
        expect(holdSpy).not.toHaveBeenCalled();
        expect(noteSpy).not.toHaveBeenCalled();
        // A discarded hold would have armed the gate's timeout timer.
        expect(vi.getTimerCount()).toBe(0);
    });

    it('does not write client state while rendering: StrictMode double render commits once', async () => {
        const noteSpy = vi.spyOn(clientApi, 'noteAuthState');
        mockUseAuth.mockReturnValue(auth());
        mockGetAccessTokenSilently.mockReturnValue(new Promise<string>(() => {}));
        let notedDuringRender = -1;
        const Probe = () => {
            notedDuringRender = noteSpy.mock.calls.length;
            return null;
        };
        // Probe renders after AuthTokenSync in the same pass but before any effect.
        render(
            <StrictMode>
                <AuthTokenSync />
                <Probe />
            </StrictMode>,
        );
        expect(notedDuringRender).toBe(0);
        await act(async () => {});
        expect(noteSpy).toHaveBeenCalledWith(true);
    });

    it('does not re-hold once the token is synced for the authenticated session', async () => {
        mockUseAuth.mockReturnValue(auth());
        mockGetAccessTokenSilently.mockResolvedValue('tok');
        const { rerender } = render(<AuthTokenSync />);
        await waitFor(() => expect(markReadySpy).toHaveBeenCalled());
        holdSpy.mockClear();
        rerender(<AuthTokenSync />);
        expect(holdSpy).not.toHaveBeenCalled();
    });

    it('ignores a token that resolves after unmount', async () => {
        let resolve!: (t: string) => void;
        mockGetAccessTokenSilently.mockReturnValue(new Promise<string>((r) => (resolve = r)));
        mockUseAuth.mockReturnValue(auth());
        const { unmount } = render(<AuthTokenSync />);
        unmount();
        await act(async () => resolve('late'));
        expect(setAuthTokenSpy).not.toHaveBeenCalledWith('late');
        expect(markReadySpy).not.toHaveBeenCalled();
    });

    it('ignores a failure that arrives after unmount', async () => {
        let reject!: (e: Error) => void;
        mockGetAccessTokenSilently.mockReturnValue(new Promise<string>((_, r) => (reject = r)));
        mockUseAuth.mockReturnValue(auth());
        const err = vi.spyOn(console, 'error').mockImplementation(() => {});
        const { unmount } = render(<AuthTokenSync />);
        unmount();
        await act(async () => reject(new Error('x')));
        expect(setAuthTokenSpy).not.toHaveBeenCalled();
        err.mockRestore();
    });

    it('registers a provider-agnostic bridge: forced refresh, login with returnTo, and cleanup', async () => {
        mockUseAuth.mockReturnValue(auth());
        mockGetAccessTokenSilently.mockResolvedValue('tok');
        const { unmount } = render(<AuthTokenSync />);
        const bridge = configureSpy.mock.calls[0][0]!;
        await bridge.getAccessToken(true);
        expect(mockGetAccessTokenSilently).toHaveBeenLastCalledWith({ cacheMode: 'off' });
        await bridge.getAccessToken(false);
        expect(mockGetAccessTokenSilently).toHaveBeenLastCalledWith(undefined);
        await bridge.login('/customers?x=1');
        expect(mockLoginWithRedirect).toHaveBeenCalledWith({ appState: { returnTo: '/customers?x=1' } });
        unmount();
        expect(configureSpy).toHaveBeenLastCalledWith(null);
    });

    describe('late token after the readiness timeout', () => {
        beforeEach(() => vi.useFakeTimers());
        afterEach(() => vi.useRealTimers());

        it('does not re-hold requests on a re-render after the gate timed out', async () => {
            const err = vi.spyOn(console, 'error').mockImplementation(() => {});
            let resolve!: (t: string) => void;
            mockGetAccessTokenSilently.mockReturnValue(new Promise<string>((r) => (resolve = r)));
            mockUseAuth.mockReturnValue(auth());
            const { rerender } = render(<AuthTokenSync />);
            await vi.advanceTimersByTimeAsync(clientApi.AUTH_READY_TIMEOUT_MS);
            expect(err).toHaveBeenCalledWith(expect.stringContaining('not ready'));

            const seen: Array<string | undefined> = [];
            const previous = clientApi.apiClient.defaults.adapter;
            clientApi.apiClient.defaults.adapter = async (config) => {
                seen.push(config.headers.Authorization as string | undefined);
                return { data: {}, status: 200, statusText: 'OK', headers: {}, config };
            };
            rerender(<AuthTokenSync />);
            await clientApi.apiClient.get('/api/x'); // would hang forever if held again
            expect(seen).toEqual([undefined]);

            // The late token still arrives and a later session is gated again.
            await act(async () => resolve('late'));
            expect(setAuthTokenSpy).toHaveBeenCalledWith('late');
            clientApi.holdRequestsUntilAuthReady();
            const held = clientApi.apiClient.get('/api/y');
            await vi.advanceTimersByTimeAsync(10);
            expect(seen).toHaveLength(1);
            clientApi.markAuthReady();
            await held;
            clientApi.apiClient.defaults.adapter = previous;
            err.mockRestore();
        });

        it('holds a request made in the commit where a login follows a gate timeout', async () => {
            const err = vi.spyOn(console, 'error').mockImplementation(() => {});
            mockGetAccessTokenSilently.mockReturnValue(new Promise<string>(() => {}));
            mockUseAuth.mockReturnValue(auth({ isAuthenticated: false, isLoading: true }));
            // Session still resolving: held, then it times out.
            clientApi.holdRequestsUntilAuthReady();
            const { rerender } = render(<AuthTokenSync />);
            await vi.advanceTimersByTimeAsync(clientApi.AUTH_READY_TIMEOUT_MS);
            expect(err).toHaveBeenCalledTimes(1);

            const seen: Array<string | undefined> = [];
            const previous = clientApi.apiClient.defaults.adapter;
            clientApi.apiClient.defaults.adapter = async (config) => {
                seen.push(config.headers.Authorization as string | undefined);
                return { data: {}, status: 200, statusText: 'OK', headers: {}, config };
            };
            // The login commit. A request made now (a component's passive effect) runs
            // before AuthTokenSync's passive effect, so the gate must already exist from
            // its layout effect: observed as the gate's timeout timer.
            expect(vi.getTimerCount()).toBe(0);
            let timersAtPassiveEffect = -1;
            const Probe = () => {
                useEffect(() => {
                    timersAtPassiveEffect = vi.getTimerCount();
                });
                return null;
            };
            mockUseAuth.mockReturnValue(auth());
            rerender(
                <>
                    <Probe />
                    <AuthTokenSync />
                </>,
            );
            expect(timersAtPassiveEffect).toBe(1);
            const held = clientApi.apiClient.get('/api/login-render');
            await vi.advanceTimersByTimeAsync(10);
            expect(seen).toEqual([]);
            clientApi.markAuthReady();
            await held;
            expect(seen).toEqual([undefined]);
            clientApi.apiClient.defaults.adapter = previous;
            err.mockRestore();
        });

        it('gives a new session a fresh hold when the auth state changes after a timeout', async () => {
            const err = vi.spyOn(console, 'error').mockImplementation(() => {});
            mockGetAccessTokenSilently.mockReturnValue(new Promise<string>(() => {}));
            mockUseAuth.mockReturnValue(auth());
            const { rerender } = render(<AuthTokenSync />);
            await vi.advanceTimersByTimeAsync(clientApi.AUTH_READY_TIMEOUT_MS);
            expect(err).toHaveBeenCalledTimes(1);

            const seen: Array<string | undefined> = [];
            const previous = clientApi.apiClient.defaults.adapter;
            clientApi.apiClient.defaults.adapter = async (config) => {
                seen.push(config.headers.Authorization as string | undefined);
                return { data: {}, status: 200, statusText: 'OK', headers: {}, config };
            };
            // The user logs out and in again; the provider hangs again.
            mockUseAuth.mockReturnValue(auth({ isAuthenticated: false }));
            rerender(<AuthTokenSync />);
            await act(async () => {});
            mockUseAuth.mockReturnValue(auth({ getAccessTokenSilently: () => new Promise(() => {}) }));
            rerender(<AuthTokenSync />);
            const held = clientApi.apiClient.get('/api/z');
            await vi.advanceTimersByTimeAsync(clientApi.AUTH_READY_TIMEOUT_MS - 1);
            expect(seen).toEqual([]);
            await vi.advanceTimersByTimeAsync(1);
            await held;
            expect(seen).toEqual([undefined]);
            expect(err).toHaveBeenCalledTimes(2);
            clientApi.apiClient.defaults.adapter = previous;
            err.mockRestore();
        });
    });
});
