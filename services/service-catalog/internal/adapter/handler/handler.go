// Package handler is the TMF633 Service Catalog Management REST adapter: JSON over HTTP in front
// of the ServiceSpecification use case.
package handler

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"time"

	"github.com/google/uuid"

	"tmf/pkg/rabbitmq"
	"tmf/services/service-catalog/internal/core/domain"
	"tmf/services/service-catalog/internal/core/ports"
)

const (
	// BasePath is the TMF633 resource collection.
	BasePath = "/tmf-api/serviceCatalogManagement/v4/serviceSpecification"

	maxBodyBytes = 1 << 20
	defaultLimit = 100
	maxLimit     = 500
)

// Handler serves the ServiceSpecification resource.
type Handler struct{ svc ports.SpecificationService }

// New returns a Handler over svc.
func New(svc ports.SpecificationService) *Handler { return &Handler{svc: svc} }

// Register mounts the resource's routes and a JSON 404 for every other path on mux.
func (h *Handler) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET "+BasePath, h.list)
	mux.HandleFunc("POST "+BasePath, h.create)
	mux.HandleFunc("GET "+BasePath+"/{id}", h.get)
	mux.HandleFunc("PATCH "+BasePath+"/{id}", h.patch)
	mux.HandleFunc("DELETE "+BasePath+"/{id}", h.delete)
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})
}

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var in specDTO
	if !decodeBody(w, r, &in) {
		return
	}
	spec, ok := in.toDomain()
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "invalid date in the request body")
		return
	}
	created, err := h.svc.Create(r.Context(), spec)
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Location", href(created.ID))
	writeJSON(w, http.StatusCreated, fromDomain(created))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	spec, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(spec))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest",
			"offset must be 0 or more and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	specs, total, err := h.svc.List(r.Context(), ports.ListFilter{
		Name: q.Get("name"), Version: q.Get("version"), LifecycleStatus: q.Get("lifecycleStatus"),
		Type: q.Get("@type"), Offset: offset, Limit: limit,
	})
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]specDTO, len(specs))
	for i, s := range specs {
		out[i] = fromDomain(s)
	}
	w.Header().Set("X-Total-Count", strconv.Itoa(total))
	w.Header().Set("X-Result-Count", strconv.Itoa(len(out)))
	writeJSON(w, http.StatusOK, out)
}

func (h *Handler) patch(w http.ResponseWriter, r *http.Request) {
	if !isPatchMediaType(r.Header.Get("Content-Type")) {
		writeError(w, http.StatusUnsupportedMediaType, "unsupportedMediaType",
			"Content-Type must be application/merge-patch+json or application/json")
		return
	}
	var in patchDTO
	if !decodeBody(w, r, &in) {
		return
	}
	patch, ok := in.toDomain()
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest", "invalid date in the request body")
		return
	}
	updated, err := h.svc.Patch(r.Context(), r.PathValue("id"), patch)
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(updated))
}

// isPatchMediaType reports whether the Content-Type header names a media type a merge patch may
// be sent as; parameters such as charset are ignored.
func isPatchMediaType(header string) bool {
	mediaType, _, err := mime.ParseMediaType(header)
	return err == nil && (mediaType == "application/merge-patch+json" || mediaType == "application/json")
}

func (h *Handler) delete(w http.ResponseWriter, r *http.Request) {
	if err := h.svc.Delete(r.Context(), r.PathValue("id")); err != nil {
		writeFailure(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// paging parses offset (default 0) and limit (default 100, at most 500); ok is false for a value
// that is not an integer in range.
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

// decodeBody reads one JSON document of at most maxBodyBytes into v. Unknown fields are
// ignored, as TMF clients send read-only and extension fields. It answers the error itself and
// reports false when the body is unusable.
func decodeBody(w http.ResponseWriter, r *http.Request, v any) bool {
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	err := dec.Decode(v)
	if err == nil {
		// A second document is not a valid request.
		if _, extra := dec.Token(); !errors.Is(extra, io.EOF) {
			err = errors.New("unexpected data after the JSON document")
		}
	}
	if err == nil {
		return true
	}
	var tooLarge *http.MaxBytesError
	if errors.As(err, &tooLarge) {
		writeError(w, http.StatusRequestEntityTooLarge, "payloadTooLarge", "request body is larger than 1 MiB")
		return false
	}
	writeError(w, http.StatusBadRequest, "badRequest", "request body is not valid JSON for this resource")
	return false
}

// writeFailure maps a use case error to its status. Anything unrecognised is a 500 whose cause
// is logged and never sent to the client.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case domain.IsValidation(err):
		writeError(w, http.StatusBadRequest, "invalidBody", err.Error())
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", domain.ErrNotFound.Error())
	case errors.Is(err, domain.ErrAlreadyExists):
		writeError(w, http.StatusConflict, "conflict", domain.ErrAlreadyExists.Error())
	case errors.Is(err, domain.ErrOfferingLinked):
		writeError(w, http.StatusConflict, "conflict", err.Error())
	case errors.Is(err, domain.ErrInUse):
		writeError(w, http.StatusConflict, "conflict", domain.ErrInUse.Error())
	default:
		slog.Error("service catalog request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internalError", "internal error")
	}
}

type errorBody struct {
	Code    string `json:"code"`
	Reason  string `json:"reason"`
	Message string `json:"message"`
	Status  string `json:"status"`
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, errorBody{Code: code, Reason: http.StatusText(status), Message: message, Status: strconv.Itoa(status)})
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		slog.Error("failed to write the response", "error", err)
	}
}

// Middleware carries the request's identity into its context and logs it. X-Correlation-ID is
// echoed (or generated when absent) and X-User-ID is the acting user the audit trigger records;
// the probe paths are not logged.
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
