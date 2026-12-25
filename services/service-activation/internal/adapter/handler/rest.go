package handler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
)

const (
	// MonitorPath is the TMF640 monitor collection: one monitor per activation command.
	MonitorPath = "/tmf-api/serviceActivationAndConfiguration/v4/monitor"
	// ServiceTestPath is the TMF653 serviceTest collection: the post-activation test of each activation.
	ServiceTestPath = "/tmf-api/serviceTest/v1/serviceTest"

	defaultLimit = 100
	maxLimit     = 500
)

// REST serves the read API. Activations are created by the command from the broker, never through
// this API.
type REST struct{ uc ports.Activation }

// NewREST returns the REST handler over uc.
func NewREST(uc ports.Activation) *REST { return &REST{uc: uc} }

// Register mounts the routes and a JSON 404 for every other path on mux.
func (h *REST) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+MonitorPath, h.list(monitorOf))
	mux.HandleFunc("GET "+MonitorPath+"/{id}", h.get(monitorOf))
	mux.HandleFunc("GET "+ServiceTestPath, h.list(testOf))
	mux.HandleFunc("GET "+ServiceTestPath+"/{id}", h.get(testOf))
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

type serviceRef struct {
	ID string `json:"id"`
}

// monitor is the TMF640 Monitor of an activation: requested -> inProgress, completed -> done,
// failed -> failed.
type monitor struct {
	ID             string         `json:"id"`
	Href           string         `json:"href"`
	ExternalID     string         `json:"externalId"`
	State          string         `json:"state"`
	Reason         string         `json:"reason,omitempty"`
	ServiceOrderID string         `json:"serviceOrderId"`
	ItemID         string         `json:"itemId"`
	Service        serviceRef     `json:"serviceSpecification"`
	Configuration  string         `json:"configurationRef,omitempty"`
	RolledBack     bool           `json:"rolledBack,omitempty"`
	Test           *serviceTestID `json:"serviceTest,omitempty"`
	CreatedAt      time.Time      `json:"createDate"`
	CompletedAt    *time.Time     `json:"completionDate,omitempty"`
	Type           string         `json:"@type"`
}

type serviceTestID struct {
	ID   string `json:"id"`
	Href string `json:"href"`
}

func monitorOf(a domain.Activation) any {
	state := map[string]string{domain.StateRequested: "inProgress", domain.StateCompleted: "done", domain.StateFailed: "failed"}[a.State]
	m := monitor{
		ID: a.ID, Href: MonitorPath + "/" + a.ID, ExternalID: a.ExternalID, State: state, Reason: a.Reason,
		ServiceOrderID: a.ServiceOrderID, ItemID: a.ItemID, Service: serviceRef{ID: a.SpecificationID},
		Configuration: a.ConfigurationRef, RolledBack: a.RolledBack, CreatedAt: a.CreatedAt, CompletedAt: a.CompletedAt,
		Type: "Monitor",
	}
	if a.TestResult != "" {
		m.Test = &serviceTestID{ID: a.ID, Href: ServiceTestPath + "/" + a.ID}
	}
	return m
}

// serviceTest is the TMF653 ServiceTest of an activation: it exists once the test ran (the activation
// has a configuration to test). Its id is the activation's. state is completed when the test passed
// and terminatedWithError when it failed.
type serviceTest struct {
	ID             string        `json:"id"`
	Href           string        `json:"href"`
	Name           string        `json:"name"`
	State          string        `json:"state"`
	Mode           string        `json:"mode"`
	RelatedService serviceRef    `json:"relatedService"`
	TestMeasure    []testMeasure `json:"testMeasure"`
	StartDateTime  time.Time     `json:"startDateTime"`
	EndDateTime    *time.Time    `json:"endDateTime,omitempty"`
	Type           string        `json:"@type"`
}

type testMeasure struct {
	MetricName string `json:"metricName"`
	Value      string `json:"value"`
	Detail     string `json:"detail,omitempty"`
}

func testOf(a domain.Activation) any {
	state := "planned"
	switch a.TestResult {
	case domain.TestPassed:
		state = "completed"
	case domain.TestFailed:
		state = "terminatedWithError"
	}
	t := serviceTest{
		ID: a.ID, Href: ServiceTestPath + "/" + a.ID, Name: "post-activation test of " + a.ExternalID, State: state,
		Mode: "SYSTEM", RelatedService: serviceRef{ID: a.SpecificationID}, TestMeasure: []testMeasure{},
		StartDateTime: a.CreatedAt, Type: "ServiceTest",
	}
	if a.TestResult != "" {
		t.EndDateTime = a.CompletedAt
		t.TestMeasure = []testMeasure{{MetricName: "result", Value: a.TestResult, Detail: a.TestDetail}}
	}
	return t
}

func (h *REST) get(repr func(domain.Activation) any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id := r.PathValue("id")
		if u, err := uuid.Parse(id); err != nil || u.String() != id {
			writeError(w, http.StatusNotFound, "notFound", "no such resource")
			return
		}
		a, err := h.uc.GetActivation(r.Context(), id)
		if err != nil {
			writeFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, repr(a))
	}
}

func (h *REST) list(repr func(domain.Activation) any) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		q := r.URL.Query()
		offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
		if !ok {
			writeError(w, http.StatusBadRequest, "badRequest", "offset must be >= 0 and limit between 1 and "+strconv.Itoa(maxLimit))
			return
		}
		f := domain.Filter{ServiceOrderID: q.Get("serviceOrderId"), State: q.Get("state")}
		if q.Has("serviceOrderId") && f.ServiceOrderID == "" {
			writeError(w, http.StatusBadRequest, "badRequest", "serviceOrderId must not be empty")
			return
		}
		if q.Has("state") && !domain.ValidState(f.State) {
			writeError(w, http.StatusBadRequest, "badRequest", "state must be requested, completed or failed")
			return
		}
		list, total, err := h.uc.ListActivations(r.Context(), f, offset, limit)
		if err != nil {
			writeFailure(w, err)
			return
		}
		out := make([]any, len(list))
		for i, a := range list {
			out[i] = repr(a)
		}
		w.Header().Set("X-Total-Count", strconv.Itoa(total))
		w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
		writeJSON(w, http.StatusOK, out)
	}
}

func paging(offsetRaw, limitRaw string) (offset, limit int, ok bool) {
	offset, limit = 0, defaultLimit
	var err error
	if offsetRaw != "" {
		if offset, err = strconv.Atoi(offsetRaw); err != nil || offset < 0 {
			return 0, 0, false
		}
	}
	if limitRaw != "" {
		if limit, err = strconv.Atoi(limitRaw); err != nil || limit < 1 || limit > maxLimit {
			return 0, 0, false
		}
	}
	return offset, limit, true
}

func writeFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, domain.ErrNotFound) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
		return
	}
	slog.Error("request failed", "error", err)
	writeError(w, http.StatusInternalServerError, "internalError", "internal error")
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{"code": code, "reason": http.StatusText(status), "message": message, "status": strconv.Itoa(status)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to write the response", "error", err)
	}
}

// Middleware carries the correlation id and the acting user of a request in its context (the audit
// trigger and the outbox use them), echoes the correlation id and logs the request.
func Middleware(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		correlationID := r.Header.Get(rabbitmq.HeaderCorrelationID)
		if correlationID == "" {
			correlationID = uuid.NewString()
		}
		user := r.Header.Get(rabbitmq.HeaderUserID)
		w.Header().Set(rabbitmq.HeaderCorrelationID, correlationID)
		ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyCorrelationID, correlationID)
		if user != "" {
			ctx = context.WithValue(ctx, rabbitmq.ContextKeyUserID, user)
		}

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r.WithContext(ctx))

		switch r.URL.Path {
		case "/healthz", "/readyz", "/health":
			return
		}
		logger.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(), "correlation_id", correlationID, "user", user)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}
