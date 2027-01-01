// Package handler is the TMF671 Promotion Management REST adapter: JSON over HTTP in front of the
// Promotion use case, behind bearer-token authentication.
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

	"tmf/pkg/apiauth"
	"tmf/pkg/rabbitmq"
	"tmf/services/promotion/internal/core/domain"
	"tmf/services/promotion/internal/core/ports"
)

const (
	// BasePath is the TMF671 Promotion collection.
	BasePath = "/tmf-api/promotionManagement/v4/promotion"

	// ScopeRead is the scope GET needs; ScopeWrite the one POST, PATCH and DELETE need
	// (docs/architecture/API_AUTH.md). Promotions are catalogue data with no customer, so both are
	// an operator's or a calling service's.
	ScopeRead  = "promotion:read"
	ScopeWrite = "promotion:write"

	maxBodyBytes = 1 << 20
	defaultLimit = 100
	maxLimit     = 500
)

// Handler serves the Promotion resource. Every path, an unknown one included, needs a valid bearer
// token (401) and every operation its scope (403, checked before the body or the id is read).
type Handler struct {
	svc  ports.PromotionService
	auth apiauth.Authenticator
}

// New returns a Handler over svc that accepts the tokens auth accepts. A nil auth (no issuer
// configured) mounts every path as a 503: the API is never open.
func New(svc ports.PromotionService, auth apiauth.Authenticator) *Handler {
	return &Handler{svc: svc, auth: auth}
}

// Register mounts the routes and a JSON 404 for every other path on mux, each behind the token
// check, so no path but the probes is reachable without a token.
func (h *Handler) Register(mux *http.ServeMux) {
	if h.auth == nil {
		mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) {
			writeError(w, http.StatusServiceUnavailable, "unavailable", "promotions are not configured: the service has no token issuer (AUTH_ISSUER_URL, AUTH_AUDIENCE)")
		})
		return
	}
	h.route(mux, "GET "+BasePath, ScopeRead, h.list)
	h.route(mux, "POST "+BasePath, ScopeWrite, h.create)
	h.route(mux, "GET "+BasePath+"/{id}", ScopeRead, h.get)
	h.route(mux, "PATCH "+BasePath+"/{id}", ScopeWrite, h.patch)
	h.route(mux, "DELETE "+BasePath+"/{id}", ScopeWrite, h.delete)
	mux.Handle("/", apiauth.Middleware(h.auth)(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		writeError(w, http.StatusNotFound, "notFound", "no such resource")
	})))
}

// route mounts fn behind the token check and the scope. The authenticated subject becomes the
// audit user of the writes (never a header the caller could set).
func (h *Handler) route(mux *http.ServeMux, pattern, scope string, fn http.HandlerFunc) {
	mux.Handle(pattern, apiauth.Middleware(h.auth)(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p, _ := apiauth.PrincipalFrom(r.Context())
		if !p.HasScope(scope) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="tmf-api", error="insufficient_scope", scope="`+scope+`"`)
			writeError(w, http.StatusForbidden, "forbidden", "the token does not allow this: it needs the "+scope+" scope")
			return
		}
		ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyUserID, p.Subject)
		fn(w, r.WithContext(ctx))
	})))
}

func href(id string) string { return BasePath + "/" + id }

func (h *Handler) create(w http.ResponseWriter, r *http.Request) {
	var in promotionDTO
	if !decodeBody(w, r, &in) {
		return
	}
	p, err := in.toDomain()
	if err != nil {
		writeFailure(w, err)
		return
	}
	created, err := h.svc.Create(r.Context(), p)
	if err != nil {
		writeFailure(w, err)
		return
	}
	w.Header().Set("Location", href(created.ID))
	writeJSON(w, http.StatusCreated, fromDomain(created))
}

func (h *Handler) get(w http.ResponseWriter, r *http.Request) {
	p, err := h.svc.Get(r.Context(), r.PathValue("id"))
	if err != nil {
		writeFailure(w, err)
		return
	}
	writeJSON(w, http.StatusOK, fromDomain(p))
}

func (h *Handler) list(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	offset, limit, ok := paging(q.Get("offset"), q.Get("limit"))
	if !ok {
		writeError(w, http.StatusBadRequest, "badRequest",
			"offset must be 0 or more and limit between 1 and "+strconv.Itoa(maxLimit))
		return
	}
	filter := ports.ListFilter{Offset: offset, Limit: limit}
	if q.Has("lifecycleStatus") {
		// A typo is a 400, not an empty list that looks like "no promotion".
		if filter.LifecycleStatus = q.Get("lifecycleStatus"); !domain.ValidStatus(filter.LifecycleStatus) {
			writeError(w, http.StatusBadRequest, "badRequest", "lifecycleStatus must be one of "+domain.StatusList())
			return
		}
	}
	promotions, total, err := h.svc.List(r.Context(), filter)
	if err != nil {
		writeFailure(w, err)
		return
	}
	out := make([]promotionDTO, len(promotions))
	for i, p := range promotions {
		out[i] = fromDomain(p)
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
	patch, err := in.toDomain()
	if err != nil {
		writeFailure(w, err)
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

// decodeBody reads one JSON document of at most maxBodyBytes into v. It answers the error itself
// and reports false when the body is unusable.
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

// writeFailure maps a use case error to its status: a rule of the supported subset is 422, a
// missing promotion 404. Anything unrecognised is a 500 whose cause is logged and never sent.
func writeFailure(w http.ResponseWriter, err error) {
	switch {
	case domain.IsValidation(err):
		writeError(w, http.StatusUnprocessableEntity, "invalidBody", err.Error())
	case errors.Is(err, domain.ErrNotFound):
		writeError(w, http.StatusNotFound, "notFound", domain.ErrNotFound.Error())
	default:
		slog.Error("promotion request failed", "error", err)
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

// Middleware carries the request's correlation id into its context and logs the request.
// X-Correlation-ID is echoed (or generated when absent); the probe paths are not logged. The
// acting user is not read here: it is the authenticated subject (Handler.route).
func Middleware(next http.Handler, logger *slog.Logger) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		correlationID := r.Header.Get(rabbitmq.HeaderCorrelationID)
		if correlationID == "" {
			correlationID = uuid.NewString()
		}
		w.Header().Set(rabbitmq.HeaderCorrelationID, correlationID)
		ctx := context.WithValue(r.Context(), rabbitmq.ContextKeyCorrelationID, correlationID)

		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		start := time.Now()
		next.ServeHTTP(rec, r.WithContext(ctx))

		switch r.URL.Path {
		case "/healthz", "/readyz", "/health":
			return
		}
		logger.Info("request", "method", r.Method, "path", r.URL.Path, "status", rec.status,
			"duration_ms", time.Since(start).Milliseconds(), "correlation_id", correlationID)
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
