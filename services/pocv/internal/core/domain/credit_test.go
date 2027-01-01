package domain

import "testing"

func TestExpiryReason(t *testing.T) {
	if got := ExpiryReason("ab12"); got != "review expired (ref ab12)" {
		t.Errorf("ExpiryReason(ab12) = %q", got)
	}
	if got := ExpiryReason(""); got != ReviewExpiredReason {
		t.Errorf("ExpiryReason(\"\") = %q, want the bare reason", got)
	}
}
