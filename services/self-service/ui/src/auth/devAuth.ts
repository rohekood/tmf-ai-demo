// Build-time switch for the DEV-ONLY local login (role picker + local token issuer), written
// inline in client.tsx: `import.meta.env.VITE_DEV_LOCAL_AUTH === 'true' && MODE !== 'production'`.
// Vite replaces import.meta.env with literals at build time, so with the flag off (the default)
// the whole dev login is dead code and is removed from the bundle. It is deliberately NOT part
// of the runtime config (`window.__APP_CONFIG__` / config.js): that file is editable in the
// browser and must never be able to switch on an unauthenticated token endpoint. A production
// build (`MODE === 'production'`) ignores the flag even if it is set by mistake.

/** Base URL of the local token issuer (build-time), as reachable from the browser. */
export const devIssuerUrl = (): string =>
  (import.meta.env.VITE_DEV_AUTH_ISSUER_URL || 'http://localhost:9000').replace(/\/+$/, '');

export const DEV_ROLES = ['customer', 'catalog_manager', 'customer_agent', 'admin'] as const;
export type DevRole = (typeof DEV_ROLES)[number];

// Placeholder scopes per role until the gap-010 role model defines the final names.
export const DEV_ROLE_SCOPES: Record<DevRole, string[]> = {
  customer: ['read:customers'],
  catalog_manager: ['read:catalog', 'write:catalog'],
  customer_agent: ['read:customers', 'write:customers', 'read:parties', 'write:parties'],
  admin: ['read:customers', 'write:customers', 'read:parties', 'write:parties', 'read:catalog', 'write:catalog', 'admin:debug'],
};
