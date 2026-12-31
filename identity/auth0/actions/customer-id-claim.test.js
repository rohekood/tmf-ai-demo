'use strict';
// Run: node --test identity/auth0/actions   (Node 20+, no dependencies)
const test = require('node:test');
const assert = require('node:assert/strict');
const { onExecutePostLogin, CUSTOMER_ID_CLAIM, canonicalCustomerId } = require('./customer-id-claim.js');

const ID = '3f2c9d1e-7a4b-4c55-9e0a-1b2c3d4e5f60';

// run executes the Action for a user and returns the claims set on the access and the ID token.
function run(user) {
  const access = {};
  const id = {};
  const api = {
    accessToken: { setCustomClaim: (k, v) => { access[k] = v; } },
    idToken: { setCustomClaim: (k, v) => { id[k] = v; } },
  };
  onExecutePostLogin({ user }, api);
  return { access, id };
}

test('the claim key is the one pkg/apiauth reads', () => {
  assert.equal(CUSTOMER_ID_CLAIM, 'https://tmf.rohekood.com/customer_id');
});

test('a provisioned customer gets the claim on the access token only', () => {
  const { access, id } = run({ app_metadata: { customer_id: ID } });
  assert.deepEqual(access, { [CUSTOMER_ID_CLAIM]: ID });
  assert.deepEqual(id, {});
});

test('the id is emitted in the canonical form pkg/erasure.CanonicalCustomerID gives', () => {
  const forms = [
    ID.toUpperCase(),
    ID.replaceAll('-', ''),
    `{${ID}}`,
    `urn:uuid:${ID}`,
    `urn:uuid:${ID.toUpperCase()}`,
  ];
  for (const form of forms) {
    assert.equal(canonicalCustomerId(form), ID, form);
    assert.deepEqual(run({ app_metadata: { customer_id: form } }).access, { [CUSTOMER_ID_CLAIM]: ID }, form);
  }
});

test('a user without a provisioned customer gets no claim', () => {
  for (const user of [{}, { app_metadata: {} }, { app_metadata: null }, { app_metadata: { customer_id: '' } }]) {
    assert.deepEqual(run(user).access, {}, JSON.stringify(user));
  }
});

test('user_metadata is never a source: the user can edit it', () => {
  const user = { user_metadata: { customer_id: ID, customerId: ID }, app_metadata: {} };
  assert.deepEqual(run(user).access, {});
  // ... and it never overrides the trusted value either
  const other = '11111111-2222-4333-8444-555555555555';
  const both = { user_metadata: { customer_id: other }, app_metadata: { customer_id: ID } };
  assert.deepEqual(run(both).access, { [CUSTOMER_ID_CLAIM]: ID });
});

test('a value that is not a customer uuid is omitted', () => {
  const bad = [
    null, undefined, 42, true, {}, [], [ID],
    ' ', ` ${ID}`, `${ID} `, `${ID}\n`, 'anonymous', '*', 'order:read:any',
    '3f2c9d1e-7a4b-4c55-9e0a-1b2c3d4e5f6', `${ID}0`, 'zf2c9d1e-7a4b-4c55-9e0a-1b2c3d4e5f60',
    `${ID},${ID}`, 'x'.repeat(300),
  ];
  for (const value of bad) {
    assert.equal(canonicalCustomerId(value), null, String(value));
    assert.deepEqual(run({ app_metadata: { customer_id: value } }).access, {}, String(value));
  }
});

test('an erased customer gets no claim: a tombstone id or an erasure flag', () => {
  const tombstone = 'erased-3f2c9d1e-7a4b-4c55-9e0a-1b2c3d4e5f60';
  assert.deepEqual(run({ app_metadata: { customer_id: tombstone } }).access, {});
  for (const flag of [true, 'true', '2026-12-31T10:00:00Z', 1]) {
    assert.deepEqual(run({ app_metadata: { customer_id: ID, customer_erased: flag } }).access, {}, String(flag));
  }
  // a false or absent flag does not block
  assert.deepEqual(run({ app_metadata: { customer_id: ID, customer_erased: false } }).access, { [CUSTOMER_ID_CLAIM]: ID });
});

test('a blocked user gets no claim', () => {
  assert.deepEqual(run({ blocked: true, app_metadata: { customer_id: ID } }).access, {});
});

test('the Action never throws on a malformed event', () => {
  const api = { accessToken: { setCustomClaim: () => assert.fail('no claim expected') } };
  assert.doesNotThrow(() => onExecutePostLogin({}, api));
  assert.doesNotThrow(() => onExecutePostLogin({ user: null }, api));
});
