package http

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
)

// TestGetCustomer_EnrichmentCharacterisation pins the semantic output of GetCustomer
// party enrichment (fields and values; key order is not significant).
func TestGetCustomer_EnrichmentCharacterisation(t *testing.T) {
	partyErr := errors.New("party rpc error")
	cases := []struct {
		name     string
		customer string
		party    string
		partyErr error
		want     string
	}{
		{
			name:     "individual",
			customer: `{"id":"c1","name":"Cust","partyId":"p1","nested":{"a":[1,2.50,"x"]},"n":null}`,
			party:    `{"id":"p1","@type":"Individual","givenName":"John","familyName":"Doe"}`,
			want:     `{"id":"c1","name":"Cust","partyId":"p1","nested":{"a":[1,2.50,"x"]},"n":null,"partyType":"Individual","partyName":"John Doe"}`,
		},
		{
			name:     "individual missing names",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `{"@type":"Individual"}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"Individual","partyName":" "}`,
		},
		{
			name:     "organization",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `{"@type":"Organization","tradingName":"Acme <&> Ltd","givenName":"ignored"}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"Organization","partyName":"Acme <&> Ltd"}`,
		},
		{
			name:     "unknown party type",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `{"@type":"Robot","givenName":"R"}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"Robot","partyName":""}`,
		},
		{
			name:     "party without type",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `{"givenName":"R"}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"","partyName":""}`,
		},
		{
			name:     "non-string party fields",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `{"@type":"Individual","givenName":7,"familyName":"Doe"}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"Individual","partyName":" Doe"}`,
		},
		{
			name:     "non-string party type",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `{"@type":["x"]}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"","partyName":""}`,
		},
		{
			name:     "party error null is not an error",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `{"error":null,"@type":"Organization","tradingName":"T"}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"Organization","partyName":"T"}`,
		},
		{
			name:     "party error envelope",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `{"error":"not found","code":"NOT_FOUND"}`,
			want:     `{"id":"c1","partyId":"p1"}`,
		},
		{
			name:     "party rpc error",
			customer: `{"id":"c1","partyId":"p1"}`,
			partyErr: partyErr,
			want:     `{"id":"c1","partyId":"p1"}`,
		},
		{
			name:     "invalid party json",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `not json`,
			want:     `{"id":"c1","partyId":"p1"}`,
		},
		{
			name:     "party json not an object",
			customer: `{"id":"c1","partyId":"p1"}`,
			party:    `[1,2]`,
			want:     `{"id":"c1","partyId":"p1"}`,
		},
		{
			name:     "customer without partyId",
			customer: `{"id":"c1"}`,
			want:     `{"id":"c1"}`,
		},
		{
			name:     "empty partyId",
			customer: `{"id":"c1","partyId":""}`,
			want:     `{"id":"c1","partyId":""}`,
		},
		{
			name:     "non-string partyId",
			customer: `{"id":"c1","partyId":5}`,
			want:     `{"id":"c1","partyId":5}`,
		},
		{
			name:     "existing partyName is overwritten",
			customer: `{"id":"c1","partyId":"p1","partyName":"old","partyType":"old"}`,
			party:    `{"@type":"Organization","tradingName":"New"}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"Organization","partyName":"New"}`,
		},
		{
			name:     "customer with trailing whitespace",
			customer: "{\"id\":\"c1\",\"partyId\":\"p1\"}\n  ",
			party:    `{"@type":"Organization","tradingName":"T"}`,
			want:     `{"id":"c1","partyId":"p1","partyType":"Organization","partyName":"T"}`,
		},
		{
			name:     "only partyType pre-existing",
			customer: `{"partyType":"old","partyId":"p1"}`,
			party:    `{"@type":"Individual","givenName":"A","familyName":"B"}`,
			want:     `{"partyId":"p1","partyType":"Individual","partyName":"A B"}`,
		},
		{
			name:     "customer not an object passes through",
			customer: `[1,2]`,
			want:     `[1,2]`,
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			client := &MockRPCClient{CallRPCFunc: func(_ context.Context, _, key string, _ any, _ map[string]any) ([]byte, error) {
				if key == queryPartyGet {
					return []byte(c.party), c.partyErr
				}
				return []byte(c.customer), nil
			}}
			mux := http.NewServeMux()
			NewHandler(client, nil).RegisterRoutes(mux)
			w := httptest.NewRecorder()
			mux.ServeHTTP(w, httptest.NewRequest("GET", "/api/customers/c1", nil))
			if w.Code != http.StatusOK {
				t.Fatalf("status = %d", w.Code)
			}
			if ct := w.Header().Get("Content-Type"); ct != "application/json" {
				t.Errorf("content-type = %q", ct)
			}
			var got, want any
			if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
				t.Fatalf("response not JSON: %v: %s", err, w.Body)
			}
			if err := json.Unmarshal([]byte(c.want), &want); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("got %s, want %s", w.Body, c.want)
			}
		})
	}
}
