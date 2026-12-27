package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// failingBody is a request body whose Read always fails, so handlers reach
// their "Failed to read request body" branch.
type failingBody struct{}

func (failingBody) Read([]byte) (int, error) { return 0, errors.New("read failed") }
func (failingBody) Close() error             { return nil }

// scriptedRPC answers CallRPC per routing key; unscripted keys reply `{}`.
type scriptedRPC struct {
	replies map[string][]byte
	errs    map[string]error
	calls   []string
}

func (s *scriptedRPC) client() *MockRPCClient {
	return &MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
		s.calls = append(s.calls, key)
		if err := s.errs[key]; err != nil {
			return nil, err
		}
		if b, ok := s.replies[key]; ok {
			return b, nil
		}
		return []byte(`{}`), nil
	}}
}

func TestHandlers_BodyReadFailure(t *testing.T) {
	client := &MockRPCClient{}
	h := NewHandler(client, nil)
	catalog := NewCatalogHandler(client)

	cases := []struct {
		name    string
		handler http.HandlerFunc
		path    map[string]string
	}{
		{"CreateCustomer", h.CreateCustomer, nil},
		{"UpdateCustomer", h.UpdateCustomer, map[string]string{"id": "1"}},
		{"LogInteraction", h.LogInteraction, map[string]string{"id": "1"}},
		{"Provision", h.meHandler.Provision, nil},
		{"CheckQualification", h.orderHandler.CheckQualification, nil},
		{"AddCartItem", h.orderHandler.AddCartItem, nil},
		{"CreateParty", h.partyHandler.CreateParty, nil},
		{"UpdateParty", h.partyHandler.UpdateParty, map[string]string{"id": "1"}},
		{"PatchParty", h.partyHandler.PatchParty, map[string]string{"id": "1"}},
		{"CreateCatalog", catalog.CreateCatalog, nil},
		{"UpdateCatalog", catalog.UpdateCatalog, map[string]string{"id": "1"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("POST", "/", failingBody{})
			for k, v := range tc.path {
				req.SetPathValue(k, v)
			}
			w := httptest.NewRecorder()
			tc.handler(w, req)
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", w.Code)
			}
			if !strings.Contains(w.Body.String(), "Failed to read request body") {
				t.Errorf("body = %q", w.Body.String())
			}
		})
	}
}

func TestHandlers_MissingPathValues(t *testing.T) {
	client := &MockRPCClient{CallRPCFunc: func(context.Context, string, string, any, map[string]any) ([]byte, error) {
		t.Error("no RPC expected when the id is missing")
		return nil, nil
	}}
	h := NewHandler(client, nil)

	cases := []struct {
		name    string
		handler http.HandlerFunc
	}{
		{"GetParty", h.partyHandler.GetParty},
		{"UpdateParty", h.partyHandler.UpdateParty},
		{"PatchParty", h.partyHandler.PatchParty},
		{"GetCart", h.orderHandler.GetCart},
		{"RemoveCartItem", h.orderHandler.RemoveCartItem},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest("GET", "/", strings.NewReader("{}"))
			w := httptest.NewRecorder()
			tc.handler(w, req)
			if w.Code != http.StatusBadRequest {
				t.Errorf("status = %d, want 400", w.Code)
			}
		})
	}
}

func TestSearchParties_NameFilter(t *testing.T) {
	var got any
	client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, _ string, payload any, _ map[string]any) ([]byte, error) {
		got = payload
		return []byte(`[]`), nil
	}}
	h := NewPartyHandler(client)
	w := httptest.NewRecorder()
	h.SearchParties(w, httptest.NewRequest("GET", "/api/parties?name=Acme", nil))
	m, ok := got.(map[string]*string)
	if !ok || m["name"] == nil || *m["name"] != "Acme" {
		t.Errorf("payload = %v, want name=Acme", got)
	}
}

func TestCustomer_OrganizationNameDerivation(t *testing.T) {
	rpc := &scriptedRPC{replies: map[string][]byte{
		queryPartyGet:       []byte(`{"@type":"Organization","tradingName":"Acme Ltd"}`),
		queryCustomerGet:    []byte(`{"id":"c1","partyId":"p1"}`),
		cmdCustomerOnboard:  []byte(`{"id":"c2"}`),
		queryCustomerSearch: []byte(`[]`),
	}}
	var onboarded map[string]any
	client := rpc.client()
	inner := client.CallRPCFunc
	client.CallRPCFunc = func(ctx context.Context, ex, key string, payload any, hdr map[string]any) ([]byte, error) {
		if key == cmdCustomerOnboard {
			onboarded = payload.(map[string]any)
		}
		return inner(ctx, ex, key, payload, hdr)
	}
	h := NewHandler(client, nil)

	// GetCustomer enriches the reply with the organization's trading name.
	req := httptest.NewRequest("GET", "/", nil)
	req.SetPathValue("id", "c1")
	w := httptest.NewRecorder()
	h.GetCustomer(w, req)
	var enriched map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &enriched); err != nil {
		t.Fatal(err)
	}
	if enriched["partyName"] != "Acme Ltd" || enriched["partyType"] != "Organization" {
		t.Errorf("enriched = %v", enriched)
	}

	// CreateCustomer derives the name from the organization's trading name.
	w = httptest.NewRecorder()
	h.CreateCustomer(w, httptest.NewRequest("POST", "/", strings.NewReader(`{"partyId":"p1"}`)))
	if w.Code != http.StatusCreated {
		t.Fatalf("status = %d", w.Code)
	}
	if onboarded["name"] != "Acme Ltd" {
		t.Errorf("onboarded name = %v, want Acme Ltd", onboarded["name"])
	}
}

func TestOrder_ReplyAndTimeoutBranches(t *testing.T) {
	notFound := []byte(`{"error":"saga not found"}`)

	t.Run("QualificationSessionTimeout", func(t *testing.T) {
		rpc := &scriptedRPC{errs: map[string]error{queryQualSessionGet: context.DeadlineExceeded}}
		h := NewOrderHandler(rpc.client())
		req := httptest.NewRequest("GET", "/", nil)
		req.SetPathValue("sessionId", "s1")
		w := httptest.NewRecorder()
		h.GetQualificationSession(w, req)
		if w.Code != http.StatusGatewayTimeout {
			t.Errorf("status = %d, want 504", w.Code)
		}
	})

	t.Run("QualificationSessionNotFound", func(t *testing.T) {
		rpc := &scriptedRPC{replies: map[string][]byte{queryQualSessionGet: notFound}}
		h := NewOrderHandler(rpc.client())
		req := httptest.NewRequest("GET", "/", nil)
		req.SetPathValue("sessionId", "s1")
		w := httptest.NewRecorder()
		h.GetQualificationSession(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", w.Code)
		}
	})

	t.Run("CartNotFound", func(t *testing.T) {
		rpc := &scriptedRPC{replies: map[string][]byte{queryCartGet: notFound, queryPartySearch: []byte(`[{"id":"p1"}]`), queryCustomerSearch: []byte(`[{"id":"` + testCustomer + `"}]`)}}
		h := NewOrderHandler(rpc.client())
		req := asCaller(httptest.NewRequest("GET", "/", nil))
		req.SetPathValue("cartId", testCartID)
		w := httptest.NewRecorder()
		h.GetCart(w, req)
		if w.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", w.Code)
		}
	})
}

func TestMe_LookupAndCreateFailures(t *testing.T) {
	boom := errors.New("boom")
	partyHit := []byte(`[{"id":"p1"}]`)

	resolve := func(rpc *scriptedRPC) int {
		h := NewMeHandler(rpc.client())
		w := httptest.NewRecorder()
		h.ResolveCustomer(w, withEmail(httptest.NewRequest("GET", "/", nil), "u@example.com"))
		return w.Code
	}
	provision := func(rpc *scriptedRPC, body string) (int, string) {
		h := NewMeHandler(rpc.client())
		w := httptest.NewRecorder()
		h.Provision(w, withEmail(httptest.NewRequest("POST", "/", strings.NewReader(body)), "u@example.com"))
		return w.Code, w.Body.String()
	}
	const profile = `{"givenName":"A","familyName":"B"}`

	t.Run("ResolvePartyLookupError", func(t *testing.T) {
		if c := resolve(&scriptedRPC{errs: map[string]error{queryPartySearch: boom}}); c != 500 {
			t.Errorf("status = %d", c)
		}
	})
	t.Run("ResolveCustomerLookupError", func(t *testing.T) {
		if c := resolve(&scriptedRPC{
			replies: map[string][]byte{queryPartySearch: partyHit},
			errs:    map[string]error{queryCustomerSearch: boom},
		}); c != 500 {
			t.Errorf("status = %d", c)
		}
	})
	t.Run("ProvisionInvalidJSON", func(t *testing.T) {
		if c, _ := provision(&scriptedRPC{}, "{"); c != 400 {
			t.Errorf("status = %d", c)
		}
	})
	t.Run("ProvisionPartyLookupError", func(t *testing.T) {
		if c, _ := provision(&scriptedRPC{errs: map[string]error{queryPartySearch: boom}}, profile); c != 500 {
			t.Errorf("status = %d", c)
		}
	})
	t.Run("ProvisionPartyCreateFailsAndStillMissing", func(t *testing.T) {
		rpc := &scriptedRPC{
			replies: map[string][]byte{queryPartySearch: []byte(`[]`)},
			errs:    map[string]error{cmdPartyCreate: boom},
		}
		c, body := provision(rpc, profile)
		if c != 500 || !strings.Contains(body, "Failed to create party") {
			t.Errorf("status = %d body = %q", c, body)
		}
	})
	t.Run("ProvisionPartyCreateRaceRecovers", func(t *testing.T) {
		// First lookup misses, create loses the race, the re-resolve finds the winner.
		searches := 0
		client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
			switch key {
			case queryPartySearch:
				searches++
				if searches == 1 {
					return []byte(`[]`), nil
				}
				return partyHit, nil
			case cmdPartyCreate:
				return nil, boom
			case queryCustomerSearch:
				return []byte(`[{"id":"c1"}]`), nil
			}
			return []byte(`{}`), nil
		}}
		w := httptest.NewRecorder()
		NewMeHandler(client).Provision(w, withEmail(httptest.NewRequest("POST", "/", strings.NewReader(profile)), "u@example.com"))
		if w.Code != http.StatusCreated || !strings.Contains(w.Body.String(), `"partyId":"p1"`) {
			t.Errorf("status = %d body = %q", w.Code, w.Body.String())
		}
	})
	t.Run("ProvisionCustomerLookupError", func(t *testing.T) {
		rpc := &scriptedRPC{
			replies: map[string][]byte{queryPartySearch: partyHit},
			errs:    map[string]error{queryCustomerSearch: boom},
		}
		if c, _ := provision(rpc, profile); c != 500 {
			t.Errorf("status = %d", c)
		}
	})
	t.Run("ProvisionCustomerCreateError", func(t *testing.T) {
		rpc := &scriptedRPC{
			replies: map[string][]byte{queryPartySearch: partyHit, queryCustomerSearch: []byte(`[]`)},
			errs:    map[string]error{cmdCustomerOnboard: boom},
		}
		if c, _ := provision(rpc, profile); c != 500 {
			t.Errorf("status = %d", c)
		}
	})
	t.Run("ProvisionCustomerCreateReplyError", func(t *testing.T) {
		rpc := &scriptedRPC{replies: map[string][]byte{
			queryPartySearch:    partyHit,
			queryCustomerSearch: []byte(`[]`),
			cmdCustomerOnboard:  []byte(`{"error":"duplicate"}`),
		}}
		if c, body := provision(rpc, profile); c != 422 || !strings.Contains(body, "duplicate") {
			t.Errorf("status = %d body = %q", c, body)
		}
	})
	t.Run("ProvisionPartyCreateWithPhoneAndAddress", func(t *testing.T) {
		var created map[string]any
		client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, payload any, _ map[string]any) ([]byte, error) {
			switch key {
			case cmdPartyCreate:
				created = payload.(map[string]any)
			case queryPartySearch, queryCustomerSearch:
				return []byte(`[]`), nil
			}
			return []byte(`{}`), nil
		}}
		body := `{"givenName":"A","familyName":"B","phone":"123","city":"Paris"}`
		w := httptest.NewRecorder()
		NewMeHandler(client).Provision(w, withEmail(httptest.NewRequest("POST", "/", strings.NewReader(body)), "u@example.com"))
		if w.Code != http.StatusCreated {
			t.Fatalf("status = %d body = %q", w.Code, w.Body.String())
		}
		mediums, _ := created["contactMediums"].([]map[string]any)
		types := []string{}
		for _, m := range mediums {
			types = append(types, m["mediumType"].(string))
		}
		if strings.Join(types, ",") != "email,phone,address" {
			t.Errorf("contact mediums = %v", types)
		}
	})
}

func TestMe_HelperErrors(t *testing.T) {
	boom := errors.New("boom")
	ctx := context.Background()

	t.Run("FindPartyByEmailRPCError", func(t *testing.T) {
		h := NewMeHandler((&scriptedRPC{errs: map[string]error{queryPartySearch: boom}}).client())
		if _, _, err := h.findPartyByEmail(ctx, "e", nil); !errors.Is(err, boom) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("FindPartyByEmailBadJSON", func(t *testing.T) {
		h := NewMeHandler((&scriptedRPC{replies: map[string][]byte{queryPartySearch: []byte(`nope`)}}).client())
		if _, _, err := h.findPartyByEmail(ctx, "e", nil); err == nil {
			t.Error("expected unmarshal error")
		}
	})
	t.Run("FindCustomerRPCError", func(t *testing.T) {
		h := NewMeHandler((&scriptedRPC{errs: map[string]error{queryCustomerSearch: boom}}).client())
		if _, _, err := h.findCustomerByPartyID(ctx, "p", nil); !errors.Is(err, boom) {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("FindCustomerBadJSON", func(t *testing.T) {
		h := NewMeHandler((&scriptedRPC{replies: map[string][]byte{queryCustomerSearch: []byte(`{`)}}).client())
		if _, _, err := h.findCustomerByPartyID(ctx, "p", nil); err == nil {
			t.Error("expected unmarshal error")
		}
	})
	t.Run("CreatePartyReplyError", func(t *testing.T) {
		h := NewMeHandler((&scriptedRPC{replies: map[string][]byte{cmdPartyCreate: []byte(`{"error":"dup"}`)}}).client())
		if err := h.createParty(ctx, "p", "e", provisionRequest{}, nil); err == nil || err.Error() != "dup" {
			t.Errorf("err = %v", err)
		}
	})
	t.Run("FirstResultBadJSON", func(t *testing.T) {
		if _, _, err := firstResult([]byte(`x`)); err == nil {
			t.Error("expected error")
		}
	})
}
