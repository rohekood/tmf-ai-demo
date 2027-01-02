// Package identity is the BFF's port to the identity provider's user profile: it writes the
// customer id the Login Action turns into the access-token claim, and clears it on erasure
// (docs/interfaces/external/identity-provider.md sections 2.2 and 2.3).
//
// The real adapter is Auth0 (the Management API); Mock is the stand-in for tests and the dev stack.
// Only app_metadata is ever written: user_metadata is editable by the user, so a claim taken from it
// would let any user name another customer's id.
package identity

import "context"

// Provider writes the customer link into the identity provider's user profile.
type Provider interface {
	// SetCustomerID records customerID as the customer of the user (the token subject, e.g.
	// "auth0|..."): app_metadata.customer_id = customerID, and app_metadata.customer_erased removed
	// (a person erased earlier who signs up again is a new customer). It is idempotent.
	SetCustomerID(ctx context.Context, userID, customerID string) error
	// ClearCustomerID removes app_metadata.customer_id from every user that names customerID and sets
	// app_metadata.customer_erased on them. A customer no user names is not an error (the write is
	// idempotent, and a customer may never have logged in).
	ClearCustomerID(ctx context.Context, customerID string) error
}
