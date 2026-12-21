import { render, waitFor, act } from '@testing-library/react';
import { describe, it, expect, vi, beforeEach } from 'vitest';
import { AuthTokenSync } from './AuthTokenSync';
import * as clientApi from '../../api/client';

const mockGetAccessTokenSilently = vi.fn();
const mockLoginWithRedirect = vi.fn();
const mockUseAuth = vi.fn();

vi.mock('../../auth/context', () => ({
    useAuth: () => mockUseAuth(),
}));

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
    beforeEach(() => {
        vi.clearAllMocks();
        clientApi.markAuthReady();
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
});
