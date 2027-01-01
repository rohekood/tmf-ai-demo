package domain

import "testing"

func TestExpiryReason(t *testing.T) {
	if got := ExpiryReason("ab12"); got != "review expired (ref ab12)" {
		t.Errorf("ExpiryReason(ab12) = %q", got)
	}
}
