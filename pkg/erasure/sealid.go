package erasure

import (
	"errors"
	"fmt"
)

// SealID encrypts a customer id for storage next to a request (the completion ledger's
// erasure_requests row), with the current ledger key, bound to the request id, the customer_ref and
// the key version so a ciphertext cannot be moved to another request. It returns the sealed value
// and the key version it was sealed under; OpenID reverses it. It is the same sealing the journal
// entry uses (Writer.AppendRequest), so a service that must remember the id between recording an
// intent and carrying it out never stores the clear id. It needs the ledger key: use LoadKeys.
func (k *Keys) SealID(requestID, customerID string) (sealed, keyVersion string, err error) {
	if !k.hasLedger() {
		return "", "", ErrNoLedgerKey
	}
	if err := ValidateCustomerID(customerID); err != nil {
		return "", "", err
	}
	if !requestIDPattern.MatchString(requestID) {
		return "", "", fmt.Errorf("erasure: request id %q: want 1 to 128 letters, digits, dot, dash or underscore", requestID)
	}
	version := k.current
	return seal(k.ledger[version], customerID, requestID, k.CustomerRef(customerID), version), version, nil
}

// OpenID decrypts a value SealID produced for requestID and customerRef under keyVersion. It fails
// when the key version is unknown (a rotated-out key that was not kept), the value was altered or
// belongs to another request, or the id does not hash to customerRef.
func (k *Keys) OpenID(requestID, customerRef, keyVersion, sealed string) (string, error) {
	key, ok := k.ledgerKey(keyVersion)
	if !ok {
		return "", errors.New("erasure: unknown ledger key version " + keyVersion)
	}
	id, err := open(key, sealed, requestID, customerRef, keyVersion)
	if err != nil {
		return "", err
	}
	if k.CustomerRef(id) != customerRef {
		return "", errors.New("erasure: customer_ref is not the HMAC of the id")
	}
	return id, nil
}
