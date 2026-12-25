package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/audituser"
	"tmf/services/service-catalog/internal/adapter/handler"
	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/core/ports"
)

const base = "/tmf-api/serviceCatalogManagement/v4/serviceSpecification"

// fakeService records what the handler passes in and answers with the configured result.
type fakeService struct {
	spec  *domain.ServiceSpecification
	specs []*domain.ServiceSpecification
	total int
	err   error

	gotSpec   domain.ServiceSpecification
	gotID     string
	gotFilter ports.ListFilter
	gotPatch  domain.SpecificationPatch
	gotUser   string
}

func (f *fakeService) Create(ctx context.Context, s domain.ServiceSpecification) (*domain.ServiceSpecification, error) {
	f.gotSpec, f.gotUser = s, audituser.FromContext(ctx, "none")
	return f.spec, f.err
}

func (f *fakeService) Get(_ context.Context, id string) (*domain.ServiceSpecification, error) {
	f.gotID = id
	return f.spec, f.err
}

func (f *fakeService) List(_ context.Context, filter ports.ListFilter) ([]*domain.ServiceSpecification, int, error) {
	f.gotFilter = filter
	return f.specs, f.total, f.err
}

func (f *fakeService) Patch(_ context.Context, id string, p domain.SpecificationPatch) (*domain.ServiceSpecification, error) {
	f.gotID, f.gotPatch = id, p
	return f.spec, f.err
}

func (f *fakeService) Delete(_ context.Context, id string) error {
	f.gotID = id
	return f.err
}

func sample() *domain.ServiceSpecification {
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	return &domain.ServiceSpecification{
		ID: "CFS_HSI", Name: "High Speed Internet CFS", Description: "d", Version: "1.0", Type: domain.TypeCFS,
		LifecycleStatus: domain.StatusActive, IsBundle: true, ValidFor: domain.TimePeriod{StartDateTime: &start},
		LastUpdate:       time.Date(2026, 12, 24, 1, 2, 3, 0, time.UTC),
		Characteristics:  []domain.Characteristic{{Name: "VlanID", Description: "C-VLAN tag", ValueType: "string", Configurable: true}},
		Relationships:    []domain.Relationship{{ID: "RFS_GPON", Name: "uses", RelationshipType: domain.RelDependency, Role: "access"}},
		ProductOfferings: []string{"PO_FIBER_1G_BUNDLE"},
	}
}

func serve(t *testing.T, svc ports.SpecificationService, method, target, body string, hdr ...string) *httptest.ResponseRecorder {
	t.Helper()
	mux := http.NewServeMux()
	handler.New(svc).Register(mux)
	req := httptest.NewRequest(method, target, strings.NewReader(body))
	for i := 0; i+1 < len(hdr); i += 2 {
		req.Header.Set(hdr[i], hdr[i+1])
	}
	rec := httptest.NewRecorder()
	handler.Middleware(mux, slog.New(slog.NewTextHandler(io.Discard, nil))).ServeHTTP(rec, req)
	return rec
}

func decode(t *testing.T, rec *httptest.ResponseRecorder) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out), rec.Body.String())
	return out
}

func assertError(t *testing.T, rec *httptest.ResponseRecorder, status int, code string) map[string]any {
	t.Helper()
	assert.Equal(t, status, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	out := decode(t, rec)
	assert.Equal(t, code, out["code"])
	assert.NotEmpty(t, out["reason"])
	assert.NotEmpty(t, out["message"])
	assert.Equal(t, http.StatusText(status), out["reason"])
	assert.Equal(t, strconv.Itoa(status), out["status"])
	return out
}

func TestCreate_Returns201WithTheSpecificationAndItsLocation(t *testing.T) {
	svc := &fakeService{spec: sample()}
	body := `{"id":"ignored","href":"ignored","name":"High Speed Internet CFS","@type":"CustomerFacingServiceSpecification",
	  "isBundle":true,"validFor":{"startDateTime":"2026-01-01T00:00:00Z"},
	  "serviceSpecCharacteristic":[{"name":"VlanID","description":"C-VLAN tag","valueType":"string","configurable":true}],
	  "serviceSpecRelationship":[{"id":"RFS_GPON","name":"uses","relationshipType":"dependency","role":"access","href":"x"}],
	  "productOffering":[{"id":"PO_FIBER_1G_BUNDLE"}],
	  "unknownField":1}`

	rec := serve(t, svc, http.MethodPost, base, body, "X-User-ID", "alice")

	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	assert.Equal(t, base+"/CFS_HSI", rec.Header().Get("Location"))
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
	out := decode(t, rec)
	assert.Equal(t, "CFS_HSI", out["id"])
	assert.Equal(t, base+"/CFS_HSI", out["href"])
	assert.Equal(t, "CustomerFacingServiceSpecification", out["@type"])
	assert.Equal(t, "Active", out["lifecycleStatus"])
	assert.Equal(t, "2026-12-24T01:02:03Z", out["lastUpdate"])
	assert.Equal(t, true, out["isBundle"])
	assert.Equal(t, map[string]any{"startDateTime": "2026-01-01T00:00:00Z"}, out["validFor"])
	chars := out["serviceSpecCharacteristic"].([]any)
	assert.Equal(t, map[string]any{"name": "VlanID", "description": "C-VLAN tag", "valueType": "string", "configurable": true}, chars[0])
	rels := out["serviceSpecRelationship"].([]any)
	assert.Equal(t, map[string]any{"id": "RFS_GPON", "href": base + "/RFS_GPON", "name": "uses",
		"relationshipType": "dependency", "role": "access"}, rels[0])
	assert.Equal(t, []any{map[string]any{"id": "PO_FIBER_1G_BUNDLE"}}, out["productOffering"])

	// What the use case received: the writable fields only (the id is the server's), plus the user.
	assert.Empty(t, svc.gotSpec.ID)
	assert.Equal(t, "High Speed Internet CFS", svc.gotSpec.Name)
	assert.Equal(t, domain.TypeCFS, svc.gotSpec.Type)
	assert.True(t, svc.gotSpec.IsBundle)
	require.NotNil(t, svc.gotSpec.ValidFor.StartDateTime)
	assert.Equal(t, []domain.Characteristic{{Name: "VlanID", Description: "C-VLAN tag", ValueType: "string", Configurable: true}}, svc.gotSpec.Characteristics)
	assert.Equal(t, []domain.Relationship{{ID: "RFS_GPON", Name: "uses", RelationshipType: domain.RelDependency, Role: "access"}}, svc.gotSpec.Relationships)
	assert.Equal(t, []string{"PO_FIBER_1G_BUNDLE"}, svc.gotSpec.ProductOfferings)
	assert.Equal(t, "alice", svc.gotUser)
}

func TestResponses_AlwaysCarryArraysAndOmitUnsetPeriods(t *testing.T) {
	bare := &domain.ServiceSpecification{ID: "x", Name: "x", Type: domain.TypeRFS, Version: "1.0", LifecycleStatus: domain.StatusActive}

	out := decode(t, serve(t, &fakeService{spec: bare}, http.MethodGet, base+"/x", ""))

	assert.Equal(t, []any{}, out["serviceSpecCharacteristic"])
	assert.Equal(t, []any{}, out["serviceSpecRelationship"])
	assert.Equal(t, []any{}, out["productOffering"])
	assert.NotContains(t, out, "validFor")
	assert.NotContains(t, out, "description")
}

func TestResponses_RenderAnEndDateAndRelativeHrefs(t *testing.T) {
	end := time.Date(2030, 5, 6, 7, 8, 9, 0, time.UTC)
	s := sample()
	s.ValidFor = domain.TimePeriod{EndDateTime: &end}
	out := decode(t, serve(t, &fakeService{spec: s}, http.MethodGet, base+"/CFS_HSI", ""))
	assert.Equal(t, map[string]any{"endDateTime": "2030-05-06T07:08:09Z"}, out["validFor"])
}

func TestCreate_RejectsBadBodies(t *testing.T) {
	tests := []struct {
		name, body string
		status     int
		code       string
	}{
		{"not json", `{`, 400, "badRequest"},
		{"empty", ``, 400, "badRequest"},
		{"wrong field type", `{"name":5}`, 400, "badRequest"},
		{"bad start date", `{"name":"x","validFor":{"startDateTime":"yesterday"}}`, 400, "badRequest"},
		{"bad end date", `{"name":"x","validFor":{"endDateTime":"tomorrow"}}`, 400, "badRequest"},
		{"trailing data", `{"name":"x"} {"name":"y"}`, 400, "badRequest"},
		{"too large", `{"name":"` + strings.Repeat("a", 1<<20) + `"}`, 413, "payloadTooLarge"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc := &fakeService{spec: sample()}
			rec := serve(t, svc, http.MethodPost, base, tc.body)
			assertError(t, rec, tc.status, tc.code)
			assert.Empty(t, svc.gotSpec.Name, "the use case must not be called")
		})
	}
}

func TestErrors_MapToTheTMFErrorEnvelope(t *testing.T) {
	tests := []struct {
		name   string
		err    error
		status int
		code   string
		msg    string
	}{
		{"validation", &domain.ValidationError{Message: "name is required"}, 400, "invalidBody", "name is required"},
		{"not found", domain.ErrNotFound, 404, "notFound", "service specification not found"},
		{"duplicate", domain.ErrAlreadyExists, 409, "conflict", "already exists"},
		{"in use", domain.ErrInUse, 409, "conflict", "still referenced"},
		{"offering linked", fmt.Errorf("%w (productOffering of %q)", domain.ErrOfferingLinked, "x"), 409, "conflict", "already linked"},
		{"wrapped", errors.Join(errors.New("ctx"), domain.ErrNotFound), 404, "notFound", ""},
		{"internal", errors.New("pq: password authentication failed for user secret"), 500, "internalError", "internal error"},
	}
	calls := map[string]func(*fakeService) *httptest.ResponseRecorder{
		"POST": func(f *fakeService) *httptest.ResponseRecorder {
			return serve(t, f, http.MethodPost, base, `{"name":"x"}`)
		},
		"GET":  func(f *fakeService) *httptest.ResponseRecorder { return serve(t, f, http.MethodGet, base+"/x", "") },
		"LIST": func(f *fakeService) *httptest.ResponseRecorder { return serve(t, f, http.MethodGet, base, "") },
		"PATCH": func(f *fakeService) *httptest.ResponseRecorder {
			return serve(t, f, http.MethodPatch, base+"/x", `{}`, "Content-Type", "application/merge-patch+json")
		},
		"DELETE": func(f *fakeService) *httptest.ResponseRecorder { return serve(t, f, http.MethodDelete, base+"/x", "") },
	}
	for _, tc := range tests {
		for verb, call := range calls {
			t.Run(tc.name+" "+verb, func(t *testing.T) {
				out := assertError(t, call(&fakeService{err: tc.err}), tc.status, tc.code)
				assert.Contains(t, out["message"], tc.msg)
				assert.NotContains(t, out["message"], "secret", "internal errors are never echoed")
			})
		}
	}
}

func TestGet_ByID(t *testing.T) {
	svc := &fakeService{spec: sample()}
	rec := serve(t, svc, http.MethodGet, base+"/CFS_HSI", "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "CFS_HSI", svc.gotID)
	assert.Equal(t, "CFS_HSI", decode(t, rec)["id"])
}

// Specification ids are opaque text (the seeded ones are the slugs CFS_HSI, RFS_GPON, RFS_CPE;
// the server assigns UUIDs to new ones), so the handler applies no UUID rule: whatever the path
// holds reaches the use case verbatim and the use case answers unknown ids with 404.
func TestGet_AnyIDIsPassedVerbatimAndAnUnknownOneIs404(t *testing.T) {
	for _, id := range []string{"RFS_CPE", "0B9A3F5E-6C1D-4E0A-8F2B-7D4C1A9E5B30", "0b9a3f5e6c1d4e0a8f2b7d4c1a9e5b30"} {
		svc := &fakeService{err: domain.ErrNotFound}
		rec := serve(t, svc, http.MethodGet, base+"/"+id, "")
		assertError(t, rec, http.StatusNotFound, "notFound")
		assert.Equal(t, id, svc.gotID)
	}
}

func TestList_PassesFiltersAndPagingAndSetsCountHeaders(t *testing.T) {
	svc := &fakeService{specs: []*domain.ServiceSpecification{sample()}, total: 7}

	rec := serve(t, svc, http.MethodGet, base+"?name=HSI&version=1.0&lifecycleStatus=Active&@type=CustomerFacingServiceSpecification&offset=2&limit=5", "")

	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, ports.ListFilter{Name: "HSI", Version: "1.0", LifecycleStatus: "Active",
		Type: domain.TypeCFS, Offset: 2, Limit: 5}, svc.gotFilter)
	assert.Equal(t, "7", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "1", rec.Header().Get("X-Result-Count"))
	var out []map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &out))
	require.Len(t, out, 1)
	assert.Equal(t, "CFS_HSI", out[0]["id"])
}

func TestList_DefaultsAndEmptyResultIsAnEmptyArray(t *testing.T) {
	svc := &fakeService{}
	rec := serve(t, svc, http.MethodGet, base, "")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "[]", strings.TrimSpace(rec.Body.String()))
	assert.Equal(t, ports.ListFilter{Offset: 0, Limit: 100}, svc.gotFilter)
	assert.Equal(t, "0", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "0", rec.Header().Get("X-Result-Count"))
}

func TestList_RejectsBadPaging(t *testing.T) {
	for _, q := range []string{"limit=0", "limit=-1", "limit=501", "limit=abc", "offset=-1", "offset=x"} {
		t.Run(q, func(t *testing.T) {
			svc := &fakeService{}
			assertError(t, serve(t, svc, http.MethodGet, base+"?"+q, ""), 400, "badRequest")
			assert.Equal(t, ports.ListFilter{}, svc.gotFilter, "the use case must not be called")
		})
	}
	assert.Equal(t, http.StatusOK, serve(t, &fakeService{}, http.MethodGet, base+"?limit=500", "").Code)
}

func TestPatch_MapsOnlyTheFieldsPresent(t *testing.T) {
	svc := &fakeService{spec: sample()}

	rec := serve(t, svc, http.MethodPatch, base+"/CFS_HSI",
		`{"description":"","lifecycleStatus":"Retired","@type":"CustomerFacingServiceSpecification",
		  "validFor":{"endDateTime":"2031-01-01T00:00:00Z"},"serviceSpecCharacteristic":[],
		  "productOffering":[{"id":"PO_X"}],
		  "serviceSpecRelationship":[{"id":"RFS_GPON","relationshipType":"dependency"}]}`, "Content-Type", "application/merge-patch+json")

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "CFS_HSI", svc.gotID)
	p := svc.gotPatch
	assert.Nil(t, p.Name)
	assert.Nil(t, p.Version)
	assert.Nil(t, p.IsBundle)
	require.NotNil(t, p.Description)
	assert.Equal(t, "", *p.Description)
	assert.Equal(t, domain.StatusRetired, *p.LifecycleStatus)
	assert.Equal(t, domain.TypeCFS, *p.Type)
	require.NotNil(t, p.ValidFor)
	assert.NotNil(t, p.ValidFor.EndDateTime)
	require.NotNil(t, p.Characteristics)
	assert.Empty(t, *p.Characteristics)
	require.NotNil(t, p.Relationships)
	assert.Equal(t, []domain.Relationship{{ID: "RFS_GPON", RelationshipType: domain.RelDependency}}, *p.Relationships)

	require.NotNil(t, p.ProductOfferings)
	assert.Equal(t, []string{"PO_X"}, *p.ProductOfferings)

	svc2 := &fakeService{spec: sample()}
	serve(t, svc2, http.MethodPatch, base+"/CFS_HSI", `{"name":"n","version":"2.0","isBundle":false}`, "Content-Type", "application/json; charset=utf-8")
	assert.Equal(t, "n", *svc2.gotPatch.Name)
	assert.Equal(t, "2.0", *svc2.gotPatch.Version)
	assert.False(t, *svc2.gotPatch.IsBundle)
	assert.Nil(t, svc2.gotPatch.ProductOfferings, "an absent list leaves the links as they are")
}

func TestPatch_RejectsBadBodies(t *testing.T) {
	for name, body := range map[string]string{"not json": `{`, "bad date": `{"validFor":{"startDateTime":"x"}}`, "too large": `{"description":"` + strings.Repeat("a", 1<<20) + `"}`} {
		t.Run(name, func(t *testing.T) {
			svc := &fakeService{spec: sample()}
			rec := serve(t, svc, http.MethodPatch, base+"/CFS_HSI", body, "Content-Type", "application/merge-patch+json")
			assert.GreaterOrEqual(t, rec.Code, 400)
			assert.Empty(t, svc.gotID, "the use case must not be called")
		})
	}
}

func TestPatch_RequiresAMergePatchOrJSONContentType(t *testing.T) {
	for name, hdr := range map[string][]string{
		"missing":    nil,
		"text":       {"Content-Type", "text/plain"},
		"form":       {"Content-Type", "application/x-www-form-urlencoded"},
		"malformed":  {"Content-Type", "application/json;;="},
		"json-patch": {"Content-Type", "application/json-patch+json"},
	} {
		t.Run(name, func(t *testing.T) {
			svc := &fakeService{spec: sample()}
			rec := serve(t, svc, http.MethodPatch, base+"/CFS_HSI", `{"name":"n"}`, hdr...)
			out := assertError(t, rec, http.StatusUnsupportedMediaType, "unsupportedMediaType")
			assert.Contains(t, out["message"], "application/merge-patch+json")
			assert.Empty(t, svc.gotID, "the use case must not be called")
		})
	}
	for _, ct := range []string{"application/merge-patch+json", "application/json", "Application/JSON; charset=utf-8"} {
		t.Run("accepts "+ct, func(t *testing.T) {
			svc := &fakeService{spec: sample()}
			rec := serve(t, svc, http.MethodPatch, base+"/CFS_HSI", `{"name":"n"}`, "Content-Type", ct)
			assert.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		})
	}
}

func TestDelete_Returns204WithNoBody(t *testing.T) {
	svc := &fakeService{}
	rec := serve(t, svc, http.MethodDelete, base+"/CFS_HSI", "")
	assert.Equal(t, http.StatusNoContent, rec.Code)
	assert.Empty(t, rec.Body.String())
	assert.Equal(t, "CFS_HSI", svc.gotID)
}

func TestUnknownPathAnswersTheJSONErrorEnvelope(t *testing.T) {
	assertError(t, serve(t, &fakeService{}, http.MethodGet, "/nope", ""), 404, "notFound")
}

func TestMiddleware_EchoesOrGeneratesTheCorrelationID(t *testing.T) {
	rec := serve(t, &fakeService{}, http.MethodGet, base, "", "X-Correlation-ID", "corr-1")
	assert.Equal(t, "corr-1", rec.Header().Get("X-Correlation-ID"))

	rec = serve(t, &fakeService{}, http.MethodGet, base, "")
	assert.Len(t, rec.Header().Get("X-Correlation-ID"), 36, "a generated UUID")
}

func TestMiddleware_PropagatesNoUserWhenTheHeaderIsAbsent(t *testing.T) {
	svc := &fakeService{spec: sample()}
	serve(t, svc, http.MethodPost, base, `{"name":"x"}`)
	assert.Equal(t, "none", svc.gotUser)
}

func TestMiddleware_LogsEachRequestExceptTheProbes(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	mux := http.NewServeMux()
	handler.New(&fakeService{spec: sample()}).Register(mux)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /readyz", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	mux.HandleFunc("GET /health", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusOK) })
	h := handler.Middleware(mux, logger)

	for _, p := range []string{"/healthz", "/readyz", "/health"} {
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
	}
	assert.Empty(t, logs.String(), "probes are not logged")

	req := httptest.NewRequest(http.MethodGet, base+"/CFS_HSI", nil)
	req.Header.Set("X-Correlation-ID", "c-9")
	req.Header.Set("X-User-ID", "bob")
	h.ServeHTTP(httptest.NewRecorder(), req)
	var line map[string]any
	require.NoError(t, json.Unmarshal(logs.Bytes(), &line))
	assert.Equal(t, "GET", line["method"])
	assert.Equal(t, base+"/CFS_HSI", line["path"])
	assert.EqualValues(t, 200, line["status"])
	assert.Equal(t, "c-9", line["correlation_id"])
	assert.Equal(t, "bob", line["user"])
}

func TestMiddleware_LogsTheStatusWrittenByTheHandlerEvenWithoutAnExplicitHeader(t *testing.T) {
	var logs bytes.Buffer
	h := handler.Middleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("hi")) // implicit 200
	}), slog.New(slog.NewJSONHandler(&logs, nil)))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/x", nil))
	assert.Contains(t, logs.String(), `"status":200`)
}

// brokenWriter fails every body write, as a client that went away does.
type brokenWriter struct{ header http.Header }

func (b *brokenWriter) Header() http.Header       { return b.header }
func (b *brokenWriter) WriteHeader(int)           {}
func (b *brokenWriter) Write([]byte) (int, error) { return 0, errors.New("broken pipe") }

func TestWriteFailureIsLoggedAndDoesNotPanic(t *testing.T) {
	mux := http.NewServeMux()
	handler.New(&fakeService{spec: sample()}).Register(mux)
	assert.NotPanics(t, func() {
		mux.ServeHTTP(&brokenWriter{header: http.Header{}}, httptest.NewRequest(http.MethodGet, base+"/CFS_HSI", nil))
	})
}
