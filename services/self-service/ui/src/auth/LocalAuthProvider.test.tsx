import { useEffect } from 'react';
import { render, screen, fireEvent, waitFor, act } from '@testing-library/react';
import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { LocalAuthProvider } from './LocalAuthProvider';
import { useAuth, type AuthClient } from './context';
import { CART_ID_KEY, CART_OWNER_KEY, getQualifiedLines, saveQualifiedService } from '../features/ordering/storage';

const seen = {} as { auth: AuthClient };
function Probe() {
  const current = useAuth();
  useEffect(() => { seen.auth = current; });
  return <div data-testid="p">{`${current.isAuthenticated}|${current.user?.name ?? '-'}`}</div>;
}

const tokenResponse = (token: string, expiresIn = 3600) =>
  ({ ok: true, status: 200, json: async () => ({ access_token: token, expires_in: expiresIn }) }) as Response;

const fetchMock = vi.fn();
const assign = vi.fn();

const renderProvider = () => render(<LocalAuthProvider><Probe /></LocalAuthProvider>);

describe('LocalAuthProvider', () => {
  beforeEach(() => {
    window.sessionStorage.clear();
    vi.stubGlobal('fetch', fetchMock);
    vi.stubGlobal('location', { origin: 'http://localhost', assign });
    vi.stubEnv('VITE_DEV_AUTH_ISSUER_URL', 'http://issuer.test:9000');
    fetchMock.mockResolvedValue(tokenResponse('tok-1'));
  });
  afterEach(() => {
    vi.unstubAllGlobals();
    vi.unstubAllEnvs();
  });

  it('starts anonymous, not loading, enabled', () => {
    renderProvider();
    expect(screen.getByTestId('p')).toHaveTextContent('false|-');
    expect(seen.auth.enabled).toBe(true);
    expect(seen.auth.isLoading).toBe(false);
    expect(screen.queryByRole('dialog')).toBeNull();
  });

  it('login opens the role picker, minting a token for the chosen role and returning to returnTo', async () => {
    renderProvider();
    await act(async () => { await seen.auth.loginWithRedirect({ appState: { returnTo: '/customers?x=1' } }); });
    expect(screen.getByRole('dialog', { name: 'Dev login' })).toBeInTheDocument();
    for (const r of ['customer', 'catalog_manager', 'customer_agent', 'admin']) {
      expect(screen.getByRole('button', { name: `Log in as ${r}` })).toBeInTheDocument();
    }
    fireEvent.click(screen.getByRole('button', { name: 'Log in as admin' }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith('/customers?x=1'));

    const [url, init] = fetchMock.mock.calls[0];
    expect(url).toBe('http://issuer.test:9000/token');
    expect(init.method).toBe('POST');
    const body = JSON.parse(init.body);
    expect(body).toMatchObject({ sub: 'dev|admin', email: 'admin@dev.local', roles: ['admin'] });
    expect(body.scopes).toContain('admin:debug');
    expect(screen.getByTestId('p')).toHaveTextContent('true|admin');
    expect(screen.queryByRole('dialog')).toBeNull();
    await expect(seen.auth.getAccessTokenSilently()).resolves.toBe('tok-1');
  });

  it('defaults returnTo to / when none is given', async () => {
    renderProvider();
    await act(async () => { await seen.auth.loginWithRedirect(); });
    fireEvent.click(screen.getByRole('button', { name: 'Log in as customer' }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith('/'));
  });

  it('ignores a returnTo that is not a same-origin path', async () => {
    renderProvider();
    await act(async () => { await seen.auth.loginWithRedirect({ appState: { returnTo: '//evil.com' } }); });
    fireEvent.click(screen.getByRole('button', { name: 'Log in as customer' }));
    await waitFor(() => expect(assign).toHaveBeenCalledWith('/'));
  });

  it.each(['/.//evil.com', '/a/..//evil.com', '/%2e//evil.com', '/..//evil.com', '/./\t/evil.com'])(
    'never navigates to a protocol-relative path for %j',
    async (bad) => {
      renderProvider();
      await act(async () => { await seen.auth.loginWithRedirect({ appState: { returnTo: bad } }); });
      fireEvent.click(screen.getByRole('button', { name: 'Log in as customer' }));
      await waitFor(() => expect(assign).toHaveBeenCalledWith('/'));
    },
  );

  it('shows an error and stays on the picker when the issuer fails', async () => {
    fetchMock.mockResolvedValue({ ok: false, status: 503 } as Response);
    renderProvider();
    await act(async () => { await seen.auth.loginWithRedirect(); });
    fireEvent.click(screen.getByRole('button', { name: 'Log in as customer' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('answered 503');
    expect(assign).not.toHaveBeenCalled();
    expect(screen.getByTestId('p')).toHaveTextContent('false|-');
  });

  it('stringifies a non-Error failure (network down)', async () => {
    fetchMock.mockRejectedValue('offline');
    renderProvider();
    await act(async () => { await seen.auth.loginWithRedirect(); });
    fireEvent.click(screen.getByRole('button', { name: 'Log in as customer' }));
    expect(await screen.findByRole('alert')).toHaveTextContent('offline');
  });

  it('restores the session from sessionStorage and serves the cached token', async () => {
    window.sessionStorage.setItem('dev-auth.session', JSON.stringify({ role: 'customer_agent', token: 'cached', expiresAt: Date.now() + 600_000 }));
    renderProvider();
    expect(screen.getByTestId('p')).toHaveTextContent('true|customer_agent');
    await expect(seen.auth.getAccessTokenSilently()).resolves.toBe('cached');
    await expect(seen.auth.getAccessTokenSilently({ cacheMode: 'on' })).resolves.toBe('cached');
    expect(fetchMock).not.toHaveBeenCalled();
  });

  it('re-mints for the same role when forced or about to expire', async () => {
    window.sessionStorage.setItem('dev-auth.session', JSON.stringify({ role: 'admin', token: 'old', expiresAt: Date.now() + 600_000 }));
    renderProvider();
    await expect(seen.auth.getAccessTokenSilently({ cacheMode: 'off' })).resolves.toBe('tok-1');
    expect(JSON.parse(fetchMock.mock.calls[0][1].body).roles).toEqual(['admin']);

    window.sessionStorage.setItem('dev-auth.session', JSON.stringify({ role: 'admin', token: 'old', expiresAt: Date.now() + 1000 }));
    fetchMock.mockResolvedValue(tokenResponse('tok-2'));
    await expect(seen.auth.getAccessTokenSilently()).resolves.toBe('tok-2');
    // the refreshed token is persisted
    await expect(seen.auth.getAccessTokenSilently()).resolves.toBe('tok-2');
    expect(fetchMock).toHaveBeenCalledTimes(2);
  });

  it('rejects the token request when not logged in', async () => {
    renderProvider();
    await expect(seen.auth.getAccessTokenSilently()).rejects.toThrow('Not logged in');
  });

  it.each([['not json', '{'], ['unknown role', JSON.stringify({ role: 'root', token: 't', expiresAt: 1 })]])(
    'ignores a corrupt stored session (%s)', (_n, raw) => {
      window.sessionStorage.setItem('dev-auth.session', raw);
      renderProvider();
      expect(screen.getByTestId('p')).toHaveTextContent('false|-');
    });

  it('logout forgets every remembered qualified address', () => {
    saveQualifiedService('cart-1', { street: 'Main St', number: '10', city: 'Tallinn', zip: '10001' }, 'o1', 'Fibre 500');
    renderProvider();
    seen.auth.logout();
    expect(getQualifiedLines('cart-1')).toEqual({});
    expect(window.sessionStorage.getItem('qualifiedService:cart-1')).toBeNull();
  });

  it('logout clears the session and navigates', () => {
    window.sessionStorage.setItem('dev-auth.session', JSON.stringify({ role: 'admin', token: 't', expiresAt: Date.now() + 600_000 }));
    renderProvider();
    seen.auth.logout({ logoutParams: { returnTo: 'http://localhost/bye' } });
    expect(window.sessionStorage.getItem('dev-auth.session')).toBeNull();
    expect(assign).toHaveBeenCalledWith('http://localhost/bye');
    seen.auth.logout();
    expect(assign).toHaveBeenLastCalledWith('http://localhost');
  });

  describe('the cart across dev logins', () => {
    const session = (role: string) =>
      window.sessionStorage.setItem('dev-auth.session', JSON.stringify({ role, token: 't', expiresAt: Date.now() + 3600_000 }));
    const cartKept = () => localStorage.getItem(CART_ID_KEY) === 'cart-1';
    beforeEach(() => {
      localStorage.clear();
      localStorage.setItem(CART_ID_KEY, 'cart-1');
    });

    it('keeps the cart when the role changes (customer -> admin): the dev owner is role independent', async () => {
      session('customer');
      const first = renderProvider();
      await waitFor(() => expect(localStorage.getItem(CART_OWNER_KEY)).not.toBeNull());
      const owner = localStorage.getItem(CART_OWNER_KEY);
      first.unmount();
      session('admin');
      renderProvider();
      await waitFor(() => expect(seen.auth.ownerVerified).toBe(true));
      expect(cartKept()).toBe(true);
      expect(localStorage.getItem(CART_OWNER_KEY)).toBe(owner);
    });

    it('keeps the cart across reloads without crypto.subtle (an insecure dev origin)', async () => {
      vi.stubGlobal('crypto', {});
      session('customer');
      renderProvider();
      await waitFor(() => expect(seen.auth.ownerVerified).toBe(true));
      expect(cartKept()).toBe(true);
      expect(localStorage.getItem(CART_OWNER_KEY)).toBeNull();
    });
  });
});
