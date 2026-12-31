package handler_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-activation/internal/adapter/handler"
	"tmf/services/service-activation/internal/core/domain"
)

var errBoom = errors.New("boom")

var t0 = time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)

const id1 = "11111111-1111-4111-8111-111111111111"

// fakeUC records the command and answers from fields.
type fakeUC struct {
	got             domain.ActivationRequest
	gotDeactivation domain.DeactivationRequest
	activateEr      error
	get             domain.Activation
	getErr          error
	list            []domain.Activation
	listErr         error
	filter          domain.Filter
	offset          int
	limit           int
}

func (f *fakeUC) Activate(_ context.Context, r domain.ActivationRequest) (domain.Activation, error) {
	f.got = r
	return domain.Activation{}, f.activateEr
}

func (f *fakeUC) Deactivate(_ context.Context, r domain.DeactivationRequest) (domain.Deactivation, error) {
	f.gotDeactivation = r
	return domain.Deactivation{}, f.activateEr
}

func (f *fakeUC) GetActivation(context.Context, string) (domain.Activation, error) {
	return f.get, f.getErr
}

func (f *fakeUC) ListActivations(_ context.Context, fl domain.Filter, offset, limit int) ([]domain.Activation, int, error) {
	f.filter, f.offset, f.limit = fl, offset, limit
	return f.list, 7, f.listErr
}

func TestHandleCreate_PassesTheCommandToTheUseCase(t *testing.T) {
	uc := &fakeUC{}
	body := `{"externalId":"so:1.1","serviceOrderId":"so","itemId":"1.1","sagaId":"s","serviceSpecification":{"id":"RFS_GPON","@referredType":"ResourceFacingServiceSpecification"},"serviceCharacteristic":[{"name":"vlan","value":"100"}]}`

	require.NoError(t, handler.NewEvents(uc).HandleCreate(context.Background(), []byte(body)))

	assert.Equal(t, domain.ActivationRequest{
		ExternalID: "so:1.1", ServiceOrderID: "so", ItemID: "1.1", SagaID: "s", SpecificationID: "RFS_GPON",
		SpecificationType: "ResourceFacingServiceSpecification", Characteristics: []domain.Characteristic{{Name: "vlan", Value: "100"}},
	}, uc.got)
}

func TestHandleCreate_Failures(t *testing.T) {
	t.Run("a body that is not JSON is dead-lettered", func(t *testing.T) {
		err := handler.NewEvents(&fakeUC{}).HandleCreate(context.Background(), []byte("{"))
		assert.True(t, rabbitmq.IsPermanent(err))
	})
	t.Run("an invalid command is dead-lettered", func(t *testing.T) {
		err := handler.NewEvents(&fakeUC{activateEr: domain.ErrInvalid}).HandleCreate(context.Background(), []byte("{}"))
		assert.True(t, rabbitmq.IsPermanent(err))
	})
	t.Run("any other failure is retried", func(t *testing.T) {
		err := handler.NewEvents(&fakeUC{activateEr: errBoom}).HandleCreate(context.Background(), []byte("{}"))
		assert.ErrorIs(t, err, errBoom)
		assert.False(t, rabbitmq.IsPermanent(err))
	})
}

func serve(uc *fakeUC) http.Handler {
	mux := http.NewServeMux()
	handler.NewREST(uc, testIssuerAuth()).Register(mux)
	return mux
}

// call reads path as an operator holding every scope of the API.
func call(h http.Handler, path string) *httptest.ResponseRecorder {
	return callAs(h, allScopesToken(), path)
}

// callAs reads path with the bearer token tok (none when empty).
func callAs(h http.Handler, tok, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	h.ServeHTTP(rec, req)
	return rec
}

func TestGet_RepresentsTheActivationAsMonitorAndServiceTest(t *testing.T) {
	done := t0.Add(time.Minute)
	for name, tc := range map[string]struct {
		a                  domain.Activation
		monitor, testState string
		measures           int
	}{
		"requested": {domain.Activation{ID: id1, State: domain.StateRequested}, "inProgress", "planned", 0},
		"completed": {domain.Activation{ID: id1, State: domain.StateCompleted, TestResult: domain.TestPassed, TestDetail: "ok", CompletedAt: &done}, "done", "completed", 1},
		"rejected":  {domain.Activation{ID: id1, State: domain.StateFailed, Reason: "refused", CompletedAt: &done}, "failed", "cancelled", 0},
		"test failed": {domain.Activation{ID: id1, State: domain.StateFailed, TestResult: domain.TestFailed, RolledBack: true, CompletedAt: &done},
			"failed", "terminatedWithError", 1},
	} {
		t.Run(name, func(t *testing.T) {
			tc.a.ExternalID, tc.a.SpecificationID, tc.a.CreatedAt = "so:1", "RFS_GPON", t0
			h := serve(&fakeUC{get: tc.a})

			rec := call(h, handler.MonitorPath+"/"+id1)
			require.Equal(t, http.StatusOK, rec.Code)
			var m map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &m))
			assert.Equal(t, tc.monitor, m["state"])
			assert.Equal(t, "Monitor", m["@type"])
			assert.Equal(t, handler.MonitorPath+"/"+id1, m["href"])
			_, hasTest := m["serviceTest"]
			assert.Equal(t, tc.measures == 1, hasTest, "the monitor links the test once it ran")

			rec = call(h, handler.ServiceTestPath+"/"+id1)
			require.Equal(t, http.StatusOK, rec.Code)
			var st struct {
				State          string `json:"state"`
				Type           string `json:"@type"`
				TestMeasure    []struct{ MetricName, Value string }
				EndDateTime    *time.Time
				RelatedService struct{ ID string }
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &st))
			assert.Equal(t, tc.testState, st.State)
			assert.Equal(t, "ServiceTest", st.Type)
			assert.Len(t, st.TestMeasure, tc.measures)
			assert.Equal(t, "RFS_GPON", st.RelatedService.ID)
			assert.Equal(t, tc.measures == 1 || tc.testState == "cancelled", st.EndDateTime != nil, "a test that ended has an end time")
		})
	}
}

func TestGet_Failures(t *testing.T) {
	for _, path := range []string{handler.MonitorPath, handler.ServiceTestPath} {
		assert.Equal(t, http.StatusNotFound, call(serve(&fakeUC{}), path+"/not-a-uuid").Code, "an id that is no uuid is not looked up")
		assert.Equal(t, http.StatusNotFound, call(serve(&fakeUC{}), path+"/"+"11111111-1111-4111-8111-11111111111G").Code)
		assert.Equal(t, http.StatusNotFound, call(serve(&fakeUC{}), path+"/{11111111-1111-4111-8111-111111111111}").Code, "only the canonical form")
		assert.Equal(t, http.StatusNotFound, call(serve(&fakeUC{getErr: domain.ErrNotFound}), path+"/"+id1).Code)
		assert.Equal(t, http.StatusInternalServerError, call(serve(&fakeUC{getErr: errBoom}), path+"/"+id1).Code)
	}
}

func TestList(t *testing.T) {
	uc := &fakeUC{list: []domain.Activation{{ID: id1, State: domain.StateCompleted, CreatedAt: t0}}}
	rec := call(serve(uc), handler.MonitorPath+"?serviceOrderId=so-1&state=failed&offset=5&limit=10")
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, domain.Filter{ServiceOrderID: "so-1", State: "failed"}, uc.filter)
	assert.Equal(t, 5, uc.offset)
	assert.Equal(t, 10, uc.limit)
	assert.Equal(t, "7", rec.Header().Get("X-Total-Count"))
	assert.Equal(t, "1", rec.Header().Get("X-Result-Count"))

	uc = &fakeUC{}
	rec = call(serve(uc), handler.ServiceTestPath)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "[]\n", rec.Body.String(), "an empty list is [], not null")
	assert.Equal(t, 100, uc.limit)
	assert.Zero(t, uc.offset)
	assert.Equal(t, domain.Filter{}, uc.filter)
}

func TestList_Failures(t *testing.T) {
	for _, q := range []string{"offset=-1", "offset=x", "limit=0", "limit=501", "limit=x", "serviceOrderId=", "state=", "state=done"} {
		rec := call(serve(&fakeUC{}), handler.MonitorPath+"?"+q)
		assert.Equal(t, http.StatusBadRequest, rec.Code, q)
	}
	assert.Equal(t, http.StatusInternalServerError, call(serve(&fakeUC{listErr: errBoom}), handler.MonitorPath).Code)
}

func TestUnknownPathIsAJSON404(t *testing.T) {
	rec := call(serve(&fakeUC{}), "/tmf-api/nothing")
	assert.Equal(t, http.StatusNotFound, rec.Code)
	assert.Equal(t, "application/json", rec.Header().Get("Content-Type"))
}

type brokenWriter struct{ header http.Header }

func (b *brokenWriter) Header() http.Header       { return b.header }
func (b *brokenWriter) Write([]byte) (int, error) { return 0, errBoom }
func (b *brokenWriter) WriteHeader(int)           {}

func TestWriteJSON_LogsAClientThatWentAway(t *testing.T) {
	var buf bytes.Buffer
	old := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	defer slog.SetDefault(old)

	serve(&fakeUC{list: []domain.Activation{{ID: id1}}}).ServeHTTP(&brokenWriter{header: http.Header{}},
		authedRequest(handler.MonitorPath))

	assert.Contains(t, buf.String(), "failed to write the response")
}

func TestMiddleware(t *testing.T) {
	var logs bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logs, nil))
	var seenCorrelation, seenUser any
	h := handler.Middleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenCorrelation = r.Context().Value(rabbitmq.ContextKeyCorrelationID)
		seenUser = r.Context().Value(rabbitmq.ContextKeyUserID)
		w.WriteHeader(http.StatusTeapot)
	}), logger)

	t.Run("a request keeps its correlation id, ignores X-User-ID and is logged", func(t *testing.T) {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodGet, "/tmf-api/x", nil)
		req.Header.Set(rabbitmq.HeaderCorrelationID, "corr-1")
		req.Header.Set(rabbitmq.HeaderUserID, "alice")
		h.ServeHTTP(rec, req)
		assert.Equal(t, "corr-1", rec.Header().Get(rabbitmq.HeaderCorrelationID))
		assert.Equal(t, "corr-1", seenCorrelation)
		assert.Nil(t, seenUser, "who acts is not taken from a header")
		assert.Contains(t, logs.String(), `"status":418`)
		assert.NotContains(t, logs.String(), "alice")
	})
	t.Run("a request without one gets a correlation id", func(t *testing.T) {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/tmf-api/x", nil))
		assert.NotEmpty(t, rec.Header().Get(rabbitmq.HeaderCorrelationID))
		assert.Nil(t, seenUser)
	})
	t.Run("probes are not logged", func(t *testing.T) {
		logs.Reset()
		for _, p := range []string{"/healthz", "/readyz", "/health"} {
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, p, nil))
		}
		assert.Empty(t, logs.String())
	})
}

// docs/interfaces/service-activation.json documents the command, the two events and the REST
// routes under the routing keys and paths the code uses.
func TestContractDocumentsTheCommandEventsAndRoutes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "service-activation.json"))
	require.NoError(t, err)
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(raw, &iface))

	for _, key := range []string{domain.CmdServiceActivationCreate, domain.EvtServiceActivationCompleted, domain.EvtServiceActivationFailed, "rest"} {
		doc, ok := iface[key]
		require.True(t, ok, key)
		assert.NotEmpty(t, doc.Payload, key)
		assert.NotEmpty(t, doc.Description, key)
	}
	for _, f := range []string{"externalId", "serviceOrderId", "itemId", "serviceSpecification", "serviceCharacteristic"} {
		assert.Contains(t, iface[domain.CmdServiceActivationCreate].Payload, f)
	}
	assert.Contains(t, iface[domain.EvtServiceActivationCompleted].Payload, "serviceActivation")
	assert.Contains(t, iface[domain.EvtServiceActivationFailed].Payload, "serviceActivation")
	for _, r := range []string{
		"GET " + handler.MonitorPath, "GET " + handler.MonitorPath + "/{id}",
		"GET " + handler.ServiceTestPath, "GET " + handler.ServiceTestPath + "/{id}",
	} {
		assert.Contains(t, iface["rest"].Payload, r, "%s is documented", r)
	}
}

func TestHandleDeactivate_PassesTheCommandToTheUseCase(t *testing.T) {
	uc := &fakeUC{}
	body := `{"externalId":"t:1.2","serviceOrderId":"t","itemId":"1.2","sagaId":"s","activationExternalId":"so:1.2","serviceSpecification":{"id":"RFS_GPON"}}`

	require.NoError(t, handler.NewEvents(uc).HandleDeactivate(context.Background(), []byte(body)))

	assert.Equal(t, domain.DeactivationRequest{
		ExternalID: "t:1.2", ServiceOrderID: "t", ItemID: "1.2", SagaID: "s", ActivationExternalID: "so:1.2", SpecificationID: "RFS_GPON",
	}, uc.gotDeactivation)
}

func TestHandleDeactivate_Failures(t *testing.T) {
	ctx := context.Background()
	assert.True(t, rabbitmq.IsPermanent(handler.NewEvents(&fakeUC{}).HandleDeactivate(ctx, []byte("{"))), "not JSON is dead-lettered")
	assert.True(t, rabbitmq.IsPermanent(handler.NewEvents(&fakeUC{activateEr: domain.ErrInvalid}).HandleDeactivate(ctx, []byte("{}"))))
	err := handler.NewEvents(&fakeUC{activateEr: errBoom}).HandleDeactivate(ctx, []byte("{}"))
	assert.ErrorIs(t, err, errBoom)
	assert.False(t, rabbitmq.IsPermanent(err), "any other failure is retried")
}
