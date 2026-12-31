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
const HYPHENATED = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;
const URN_PREFIX = /^urn:uuid:/i;

// canonicalCustomerId returns the lowercase hyphenated form of a uuid, or null.
//
// It accepts exactly these forms (hex digits in either case), the same set pkg/erasure.CanonicalCustomerID
// and the SQL canonical_customer_id / canonical_party_id functions accept, with the same output:
//   xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx        hyphenated
//   xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx            32 hex, no hyphens
//   {xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx}      braced, hyphenated
//   urn:uuid:xxxxxxxx-xxxx-xxxx-xxxx-xxxxxxxxxxxx   prefix in any case, hyphenated only
// Nothing else: not [uuid], (uuid), "x<uuid>y" or any other wrapping (Go's uuid.Parse would take them,
// ignoring the first and last byte of a 38 byte value; pkg/erasure does not), not urn:uuid: with 32
// unhyphenated digits, not a braced 32 hex. A rejected value gives null (no claim). The rule is pinned
// by the shared vectors pkg/erasure/testdata/customer_id_vectors.json and by the table
// customer_id_differential.json that Go generates (a corpus of mutated and wrapped variants) and the node
// test replays. A non-string returns null.
function canonicalCustomerId(value) {
  if (typeof value !== 'string') {
    return null;
  }
  let s = value;
  if (URN_PREFIX.test(s)) {
    s = s.slice('urn:uuid:'.length);
    if (!HYPHENATED.test(s)) {
      return null;
    }
  } else if (s.length === 38 && s.startsWith('{') && s.endsWith('}')) {
    s = s.slice(1, -1);
    if (!HYPHENATED.test(s)) {
      return null;
    }
  }
  const hex = HYPHENATED.test(s) ? s.replaceAll('-', '') : s;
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
