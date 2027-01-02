package identity

import (
	"context"
	"testing"
)

const (
	cust  = "0b0c1f4a-6a43-4a57-9b0b-1f6f5f2f6c11"
	other = "9f3c2d1e-1111-4222-8333-444455556666"
)

func TestMock_SetThenClear_ErasedCustomerGetsNoClaim(t *testing.T) {
	ctx := context.Background()
	m := NewMock()
	if err := m.SetCustomerID(ctx, "auth0|a", cust); err != nil {
		t.Fatal(err)
	}
	if err := m.SetCustomerID(ctx, "auth0|b", other); err != nil {
		t.Fatal(err)
	}
	if id, ok := m.Claim("auth0|a"); !ok || id != cust {
		t.Fatalf("claim before erasure = %q, %v", id, ok)
	}

	// The event may carry the id in another form than the one written.
	if err := m.ClearCustomerID(ctx, "{"+cust+"}"); err != nil {
		t.Fatal(err)
	}
	meta := m.AppMetadata("auth0|a")
	if _, has := meta[MetaCustomerID]; has || meta[MetaCustomerErased] != true {
		t.Errorf("app_metadata after erasure = %v, want no customer_id and customer_erased", meta)
	}
	if id, ok := m.Claim("auth0|a"); ok {
		t.Errorf("an erased customer still gets the claim %q", id)
	}
	if id, ok := m.Claim("auth0|b"); !ok || id != other {
		t.Errorf("another customer lost the claim: %q, %v", id, ok)
	}

	// Idempotent, and an unknown customer is not an error.
	for _, id := range []string{cust, "11111111-1111-4111-8111-111111111111"} {
		if err := m.ClearCustomerID(ctx, id); err != nil {
			t.Errorf("clear %s: %v", id, err)
		}
	}
}

func TestMock_SignUpAgainAfterErasureIsANewCustomer(t *testing.T) {
	ctx := context.Background()
	m := NewMock()
	_ = m.SetCustomerID(ctx, "auth0|a", cust)
	_ = m.ClearCustomerID(ctx, cust)
	if err := m.SetCustomerID(ctx, "auth0|a", other); err != nil {
		t.Fatal(err)
	}
	if id, ok := m.Claim("auth0|a"); !ok || id != other {
		t.Errorf("claim = %q, %v; want the new customer", id, ok)
	}
	if _, has := m.AppMetadata("auth0|a")[MetaCustomerErased]; has {
		t.Error("customer_erased must be removed when a customer is written")
	}
}

func TestMock_Validation(t *testing.T) {
	ctx := context.Background()
	m := NewMock()
	if m.SetCustomerID(ctx, "", cust) == nil || m.SetCustomerID(ctx, "u", "") == nil {
		t.Error("blank ids must be refused")
	}
	if m.ClearCustomerID(ctx, "") == nil {
		t.Error("blank customer id must be refused")
	}
	if m.AppMetadata("nobody") != nil {
		t.Error("unknown user has no metadata")
	}
	if _, ok := m.Claim("nobody"); ok {
		t.Error("unknown user has no claim")
	}
}
