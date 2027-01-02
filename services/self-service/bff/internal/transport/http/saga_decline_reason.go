package http

import "encoding/json"

// knownDeclineReasons are the decline codes a customer-facing saga status may carry: the eight
// reasons of evt.payment.transaction.declined (docs/interfaces/billing.json, Account Payment and
// mock-billing) and the two codes POCV itself records when it fails the PAYMENT step as
// PAYMENT_NOT_ATTEMPTED (same file, cmd.payment.transaction.authorize). POCV already keeps only
// code-shaped strings; this list keeps a code the contract does not name (a new provider code, an
// internal one) out of the JSON the browser receives. The UI words unknown codes generically.
var knownDeclineReasons = map[string]struct{}{
	"AmountAboveThreshold":    {},
	"PaymentMethodDeclined":   {},
	"InvalidAmount":           {},
	"InvalidRequest":          {},
	"BillingAccountNotFound":  {},
	"BillingAccountNotActive": {},
	"SagaVoided":              {},
	"IdempotencyKeyReused":    {},
	"PaymentMethodMissing":    {},
	"PaymentMethodInvalid":    {},
}

// allowListDeclineReasons returns the saga status body with every declineReason that is not in
// knownDeclineReasons dropped, at the top level and in each history entry. A body with nothing to
// drop (or one that is not a JSON object) is returned byte for byte.
func allowListDeclineReasons(body []byte) []byte {
	var saga map[string]json.RawMessage
	if json.Unmarshal(body, &saga) != nil {
		return body
	}
	changed := dropUnknownDeclineReason(saga)
	if rawHistory, ok := saga["history"]; ok {
		var entries []map[string]json.RawMessage
		if json.Unmarshal(rawHistory, &entries) == nil {
			historyChanged := false
			for _, entry := range entries {
				historyChanged = dropUnknownDeclineReason(entry) || historyChanged
			}
			if historyChanged {
				if out, err := json.Marshal(entries); err == nil {
					saga["history"] = out
					changed = true
				}
			}
		}
	}
	if !changed {
		return body
	}
	out, err := json.Marshal(saga)
	if err != nil {
		return body
	}
	return out
}

// dropUnknownDeclineReason deletes obj's declineReason unless it is a known code; it reports
// whether it deleted one.
func dropUnknownDeclineReason(obj map[string]json.RawMessage) bool {
	raw, ok := obj["declineReason"]
	if !ok {
		return false
	}
	var code string
	if json.Unmarshal(raw, &code) == nil {
		if _, known := knownDeclineReasons[code]; known {
			return false
		}
	}
	delete(obj, "declineReason")
	return true
}
