package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"reflect"
	"testing"
)

// invalidAddressSessionFixture is the body the qualification service replies with for an address GIS
// reports as INVALID_ADDRESS (services/self-service/docs/contracts). The qualification usecase test
// produces it and QualifyPage.contract.test.tsx renders it, so the constraint text reaches the UI
// unchanged only while all three agree.
const invalidAddressSessionFixture = "../../../../docs/contracts/qualification-session-invalid-address.json"

func invalidAddressSession(t *testing.T) (raw []byte, session map[string]any) {
	t.Helper()
	raw, err := os.ReadFile(invalidAddressSessionFixture)
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(raw, &session); err != nil {
		t.Fatal(err)
	}
	return raw, session
}

// POST /api/qualification/check forwards the offers of the session, constraints included, untouched.
func TestCheckQualification_ForwardsTheConstraintTextUnchanged(t *testing.T) {
	raw, want := invalidAddressSession(t)
	client := &MockRPCClient{
		PublishCommandFunc: func(context.Context, string, string, any) error { return nil },
		// The signed-in caller is resolved to a customer first (main's token-scoped qualification
		// check); only the session poll answers with the fixture.
		CallRPCFunc: callerPeers(func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
			if key != queryQualSessionGet {
				return nil, errors.New("unexpected RPC " + key)
			}
			return raw, nil
		}),
	}
	mux := http.NewServeMux()
	NewOrderHandler(client).RegisterRoutes(mux)

	w := serveAsCaller(mux, "POST", "/api/qualification/check", `{"street":"Main St","number":"12","city":"Berlin","zip":"00000"}`)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body)
	}
	var got struct {
		Status          string
		QualifiedOffers []any
	}
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got.Status != want["status"] {
		t.Errorf("status = %q, want %q", got.Status, want["status"])
	}
	if !reflect.DeepEqual(got.QualifiedOffers, want["qualifiedOffers"]) {
		t.Errorf("BFF changed the offers\n got: %v\nwant: %v", got.QualifiedOffers, want["qualifiedOffers"])
	}
	offer := got.QualifiedOffers[0].(map[string]any)
	if c, _ := offer["constraints"].([]any); len(c) != 1 || c[0] != "Address not recognised: check street, number, zip and city" {
		t.Errorf("constraints = %v", offer["constraints"])
	}
}

// GET /api/qualification/session/{id} forwards the whole session body untouched.
func TestGetQualificationSession_ForwardsTheConstraintTextUnchanged(t *testing.T) {
	raw, want := invalidAddressSession(t)
	client := &MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		return raw, nil
	}}
	mux := http.NewServeMux()
	NewOrderHandler(client).RegisterRoutes(mux)

	w := serveAsCaller(mux, "GET", "/api/qualification/session/"+want["id"].(string), "")

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200 (%s)", w.Code, w.Body)
	}
	var got map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("BFF changed the session\n got: %s\nwant: %s", w.Body, raw)
	}
}
