package erasure

// SignRequestForTest returns the entry signed with the current ledger key, as a holder of the key would.
func SignRequestForTest(k *Keys, e RequestEntry) RequestEntry {
	e.Signature = sign(k.ledger[e.KeyVersion], requestSigningInput(e))
	return e
}

// SealForTest encrypts id the way the writer does, with the version's ledger key.
func SealForTest(k *Keys, id, requestID, ref, version string) string {
	return seal(k.ledger[version], id, requestID, ref, version)
}
