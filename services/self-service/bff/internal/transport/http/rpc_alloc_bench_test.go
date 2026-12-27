package http

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// Allocation benchmarks for the BFF handlers on top of an in-process fake RPC
// client (no broker). They isolate the handler cost: request payload building,
// header map, enrichment decode/encode and the response write.
// Reproduce: see services/self-service/docs/BFF_ALLOC_BASELINE.md.

// fakeRPCClient answers every CallRPC from a routing-key keyed table of canned
// bodies, so no serialisation or network happens on the "broker" side.
type fakeRPCClient struct {
	replies map[string][]byte
}

func (f *fakeRPCClient) CallRPC(_ context.Context, _, routingKey string, _ any, _ map[string]any) ([]byte, error) {
	return f.replies[routingKey], nil
}

func (f *fakeRPCClient) PublishCommand(context.Context, string, string, any) error { return nil }

// discardWriter is an http.ResponseWriter that keeps nothing, so the benchmark
// does not measure httptest.ResponseRecorder buffer growth.
type discardWriter struct{ h http.Header }

func (d *discardWriter) Header() http.Header         { return d.h }
func (d *discardWriter) Write(p []byte) (int, error) { return len(p), nil }
func (d *discardWriter) WriteHeader(int)             {}

const (
	benchOfferingsBody = `{"items":[` +
		`{"id":"off-1","name":"Fibre 500","description":"Fibre broadband 500 Mbps","lifecycleStatus":"Active","price":{"unit":"EUR","value":39.9}},` +
		`{"id":"off-2","name":"Fibre 1000","description":"Fibre broadband 1 Gbps","lifecycleStatus":"Active","price":{"unit":"EUR","value":59.9}},` +
		`{"id":"off-3","name":"Mobile 20GB","description":"Mobile plan with 20 GB data","lifecycleStatus":"Active","price":{"unit":"EUR","value":19.9}}]}`
	benchCustomerBody = `{"id":"cust-1","name":"Jane Doe","partyId":"party-1","status":"active","segment":"residential","createdAt":"2026-01-02T03:04:05Z"}`
	benchPartyBody    = `{"id":"party-1","@type":"Individual","givenName":"Jane","familyName":"Doe","contactMedium":[{"type":"email","value":"jane@example.com"}]}`
)

func benchServe(b *testing.B, h http.HandlerFunc, r *http.Request) {
	b.Helper()
	w := &discardWriter{h: http.Header{}}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		h(w, r)
	}
}

// BenchmarkListOfferings measures a pass-through handler: one CallRPC, the
// canned body written straight back.
func BenchmarkListOfferings(b *testing.B) {
	h := NewCatalogHandler(&fakeRPCClient{replies: map[string][]byte{queryOfferingList: []byte(benchOfferingsBody)}})
	r := httptest.NewRequest(http.MethodGet, "/api/offerings", nil)
	r.Header.Set("Authorization", "Bearer token")
	benchServe(b, h.ListOfferings, r)
}

// BenchmarkGetCustomer measures the enrichment path: customer get, party get,
// unmarshal into map[string]any twice, re-marshal.
func BenchmarkGetCustomer(b *testing.B) {
	h := NewHandler(&fakeRPCClient{replies: map[string][]byte{
		queryCustomerGet: []byte(benchCustomerBody),
		queryPartyGet:    []byte(benchPartyBody),
	}}, nil)
	r := httptest.NewRequest(http.MethodGet, "/api/customers/cust-1", nil)
	r.SetPathValue("id", "cust-1")
	r.Header.Set("Authorization", "Bearer token")
	benchServe(b, h.GetCustomer, r)
}

// BenchmarkGetCustomerNoEnrichment is the same handler when the customer has
// no partyId, so the enrichment branch is skipped (decode only).
func BenchmarkGetCustomerNoEnrichment(b *testing.B) {
	h := NewHandler(&fakeRPCClient{replies: map[string][]byte{
		queryCustomerGet: []byte(`{"id":"cust-1","name":"Jane Doe","status":"active"}`),
	}}, nil)
	r := httptest.NewRequest(http.MethodGet, "/api/customers/cust-1", nil)
	r.SetPathValue("id", "cust-1")
	benchServe(b, h.GetCustomer, r)
}
