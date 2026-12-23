import { useCallback, useMemo, useRef, useState, type ReactNode } from 'react';
import { AuthContext, type AuthClient } from './context';
import { safeReturnTo } from './returnTo';
import { DEV_ROLES, DEV_ROLE_SCOPES, devIssuerUrl, type DevRole } from './devAuth';
import { Button } from '../components/button/Button';
import { clearAllQualifiedServices } from '../features/ordering/storage';
import { safeSessionItem } from '../lib/safeStorage';
import { useSessionCleanup } from './useSessionCleanup';

// DEV ONLY. Reached only through isDevLocalAuth() (build-time flag, see devAuth.ts).
// The issuer's /token endpoint is unauthenticated by design: it is only ever called from here.

const sessionItem = safeSessionItem('dev-auth.session');
/** The cart owner of every dev login, whatever the role (the token sub stays dev|<role>). */
const DEV_CART_OWNER = 'dev';
const REFRESH_MARGIN_MS = 30_000;

type Session = { role: DevRole; token: string; expiresAt: number };

const readSession = (): Session | null => {
  try {
    const s = JSON.parse(sessionItem.get() ?? 'null') as Session | null;
    return s && DEV_ROLES.includes(s.role) ? s : null;
  } catch {
    return null;
  }
};

const mintToken = async (role: DevRole): Promise<Session> => {
  const res = await fetch(`${devIssuerUrl()}/token`, {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({
      sub: `dev|${role}`,
      email: `${role}@dev.local`,
      roles: [role],
      scopes: DEV_ROLE_SCOPES[role],
    }),
  });
  if (!res.ok) throw new Error(`Local token issuer answered ${res.status}`);
  const body = (await res.json()) as { access_token: string; expires_in: number };
  const session: Session = { role, token: body.access_token, expiresAt: Date.now() + body.expires_in * 1000 };
  sessionItem.set(JSON.stringify(session));
  return session;
};

export function LocalAuthProvider({ children }: { children: ReactNode }) {
  const [role, setRole] = useState<DevRole | null>(() => readSession()?.role ?? null);
  const [pickerOpen, setPickerOpen] = useState(false);
  const [error, setError] = useState<string | null>(null);
  const returnTo = useRef('/');
  // One role-independent owner: switching role (customer -> admin) is the same dev browser user, so it keeps
  // the cart. The dev login has no real users, so an unverifiable owner (no crypto.subtle on a plain-http
  // non-localhost origin) keeps the cart too instead of clearing it on every reload.
  const ownerVerified = useSessionCleanup(role !== null, false, role ? DEV_CART_OWNER : undefined, { keepCartWhenUnverifiable: true });

  const getAccessTokenSilently = useCallback(async (options?: { cacheMode?: 'on' | 'off' | 'cache-only' }) => {
    const session = readSession();
    if (!session) throw new Error('Not logged in (dev local login)');
    if (options?.cacheMode !== 'off' && session.expiresAt - Date.now() > REFRESH_MARGIN_MS) return session.token;
    return (await mintToken(session.role)).token;
  }, []);

  const loginWithRedirect = useCallback<AuthClient['loginWithRedirect']>(async (options) => {
    returnTo.current = safeReturnTo(options?.appState?.returnTo);
    setPickerOpen(true);
  }, []);

  const logout = useCallback<AuthClient['logout']>((options) => {
    sessionItem.remove();
    clearAllQualifiedServices();
    window.location.assign(options?.logoutParams?.returnTo ?? window.location.origin);
  }, []);

  const authClient = useMemo<AuthClient>(() => ({
    enabled: true,
    disabledReason: null,
    isAuthenticated: role !== null,
    isLoading: false,
    ownerVerified,
    user: role ? { name: role, email: `${role}@dev.local` } : undefined,
    loginWithRedirect,
    logout,
    getAccessTokenSilently,
  }), [role, ownerVerified, loginWithRedirect, logout, getAccessTokenSilently]);

  const pick = async (picked: DevRole) => {
    setError(null);
    try {
      await mintToken(picked);
    } catch (e) {
      setError(e instanceof Error ? e.message : String(e));
      return;
    }
    // Like the Auth0 redirect flow: a full navigation to where the user was headed.
    setRole(picked);
    setPickerOpen(false);
    // Re-validated right before navigating (defence in depth).
    window.location.assign(safeReturnTo(returnTo.current));
  };

  return (
    <AuthContext.Provider value={authClient}>
      {children}
      {pickerOpen && (
        <div role="dialog" aria-label="Dev login" style={{ position: 'fixed', inset: 0, zIndex: 10000, display: 'grid', placeItems: 'center', background: 'rgba(0,0,0,0.6)' }}>
          <div style={{ background: '#fff', color: '#111', padding: 24, borderRadius: 8, minWidth: 320 }}>
            <h2 style={{ marginTop: 0 }}>Dev login</h2>
            <p>DEV ONLY: pick a role. A token is minted by the local token issuer.</p>
            {error && <p role="alert" style={{ color: '#b00020' }}>{error}</p>}
            <div style={{ display: 'grid', gap: 8 }}>
              {DEV_ROLES.map((r) => (
                <Button variant="primary" key={r} onClick={() => void pick(r)}>
                  Log in as {r}
                </Button>
              ))}
            </div>
          </div>
        </div>
      )}
    </AuthContext.Provider>
  );
}
