import { useEffect } from 'react';
import { render, screen, fireEvent, act, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { LocalAuthProvider } from './LocalAuthProvider';
import { breakSessionStorage } from '../test/brokenSessionStorage';
import { useAuth, type AuthClient } from './context';

const seen = {} as { auth: AuthClient };
function Probe() {
  const current = useAuth();
  useEffect(() => { seen.auth = current; });
  return <div data-testid="p">{`${current.isAuthenticated}`}</div>;
}
const fetchMock = vi.fn();
const assign = vi.fn();

let restore: () => void;

describe('LocalAuthProvider with unusable sessionStorage', () => {
  beforeEach(() => {
    restore = breakSessionStorage();
    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('location', { origin: 'http://localhost', assign });
    vi.stubEnv('VITE_DEV_AUTH_ISSUER_URL', 'http://issuer.test:9000');
    fetchMock.mockResolvedValue({ ok: true, status: 200, json: async () => ({ access_token: 'tok-mem', expires_in: 3600 }) });
  });
  afterEach(() => {
    restore();
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
    vi.unstubAllEnvs();
  });

  it('renders anonymous, mints a token and serves it from memory for the tab, and logs out', async () => {
    render(<LocalAuthProvider><Probe /></LocalAuthProvider>);
    expect(screen.getByTestId('p')).toHaveTextContent('false');
    await act(async () => { await seen.auth.loginWithRedirect(); });
    fireEvent.click(screen.getByRole('button', { name: 'Log in as admin' }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith('/'));
    await expect(seen.auth.getAccessTokenSilently()).resolves.toBe('tok-mem');
    expect(fetchMock).toHaveBeenCalledTimes(1);
    seen.auth.logout();
    await expect(seen.auth.getAccessTokenSilently()).rejects.toThrow('Not logged in');
    expect(assign).toHaveBeenLastCalledWith('http://localhost');
  });
});
