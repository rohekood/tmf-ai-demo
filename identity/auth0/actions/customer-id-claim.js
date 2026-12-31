'use strict';

// Auth0 Login Action (flow: Login / post-login): "Add customer id to access token".
//
// Adds https://tmf.rohekood.com/customer_id to the ACCESS token of a user that has a provisioned
// customer, and nothing otherwise. pkg/apiauth reads this claim to scope a customer token to its own
// records (docs/architecture/API_AUTH.md). Deployment and the tenant setup: docs/interfaces/external/identity-provider.md.
//
// Trust: the id comes ONLY from app_metadata.customer_id, which the platform's backend writes with the
// Management API after it provisioned the customer. user_metadata is editable by the user (and by any
// client with the user's token) and is never read. The Action takes no network call and holds no secret.
//
// No claim (the token is then refused by every customer-scoped route, 403) when the user has no
// customer_id, the value is not a customer uuid (an erasure tombstone "erased-<uuid>" is not one),
// app_metadata.customer_erased is set, or the user is blocked.

const CUSTOMER_ID_CLAIM = 'https://tmf.rohekood.com/customer_id';

const HEX32 = /^[0-9a-f]{32}$/i;

// canonicalCustomerId returns the lowercase hyphenated form of a uuid, whatever form it arrives in
// (upper case, unhyphenated, {braced}, urn:uuid:), exactly the forms pkg/erasure.CanonicalCustomerID
// (Go uuid.Parse) accepts. Anything else, including a non-string, returns null.
function canonicalCustomerId(value) {
  if (typeof value !== 'string') {
    return null;
  }
  let s = value;
  if (s.startsWith('urn:uuid:')) {
    s = s.slice('urn:uuid:'.length);
  } else if (s.length === 38 && s.startsWith('{') && s.endsWith('}')) {
    s = s.slice(1, -1);
  }
  const hex = s.length === 36 && /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i.test(s)
    ? s.replaceAll('-', '')
    : s;
  if (!HEX32.test(hex)) {
    return null;
  }
  const h = hex.toLowerCase();
  return `${h.slice(0, 8)}-${h.slice(8, 12)}-${h.slice(12, 16)}-${h.slice(16, 20)}-${h.slice(20)}`;
}

function onExecutePostLogin(event, api) {
  const user = event && event.user;
  if (!user || user.blocked) {
    return;
  }
  const meta = user.app_metadata;
  if (!meta || meta.customer_erased) {
    return;
  }
  const id = canonicalCustomerId(meta.customer_id);
  if (id === null) {
    return;
  }
  api.accessToken.setCustomClaim(CUSTOMER_ID_CLAIM, id);
}

module.exports = { onExecutePostLogin, canonicalCustomerId, CUSTOMER_ID_CLAIM };
