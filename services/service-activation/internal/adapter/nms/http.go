package nms

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"tmf/services/service-activation/internal/core/domain"
	"tmf/services/service-activation/internal/core/ports"
)

// maxRefLen is the longest configuration reference accepted from the network
// (docs/interfaces/external/nms.md s.2.1).
const maxRefLen = 256

// maxResponseBytes bounds what is read of an NMS answer.
const maxResponseBytes = 64 << 10

// Template says how one service specification is configured on the network: the name of the
// network's configuration profile and how the characteristics of the command are named there.
type Template struct {
	// Profile is the network's name of the configuration to apply, for example "gpon-residential".
	Profile string `json:"profile"`
	// Parameters renames a characteristic of the command to the network's parameter name; a
	// characteristic that is not listed is sent under its own name.
	Parameters map[string]string `json:"parameters"`
}

// ParseTemplates reads the templates by service specification id from JSON, for example
// {"RFS_GPON": {"profile": "gpon-residential", "parameters": {"vlan": "vlanId"}}}.
func ParseTemplates(data []byte) (map[string]Template, error) {
	var templates map[string]Template
	if err := json.Unmarshal(data, &templates); err != nil {
		return nil, fmt.Errorf("invalid NMS templates: %w", err)
	}
	for spec, t := range templates {
		if strings.TrimSpace(spec) == "" || strings.TrimSpace(t.Profile) == "" {
			return nil, errors.New("invalid NMS templates: every template needs a specification id and a profile")
		}
	}
	return templates, nil
}

// HTTPConfig configures the HTTP adapter.
type HTTPConfig struct {
	// BaseURL is the root of the NMS API (http or https), without a trailing path of its own.
	BaseURL string
	// Token is the bearer token the platform authenticates with; empty sends none.
	Token string
	// Templates are the configuration templates by service specification id; a specification with
	// no template is refused (a definite answer, retrying cannot change it).
	Templates map[string]Template
	// ApplyTimeout, TestTimeout and RollbackTimeout are the deadlines of one call, retries
	// included. Together they must stay inside the consumer's message timeout.
	ApplyTimeout, TestTimeout, RollbackTimeout time.Duration
	// Attempts is how many times one call is tried while the network answers with a transient
	// failure, within the call's deadline; every call is idempotent. At least 1.
	Attempts int
	// Backoff is the pause before the second attempt; it doubles for each further one.
	Backoff time.Duration
	// Client is the HTTP client; nil uses a plain one (the deadlines are set per call).
	Client *http.Client
}

// HTTP is the adapter to a network management system with a REST API. It implements the network
// and the service test ports; docs/interfaces/external/nms.md describes the contract and the wire
// protocol:
//
//	PUT    {base}/v1/configurations/{externalId}  apply (idempotent on the external id) -> {"ref": "..."}
//	POST   {base}/v1/configurations/{ref}/tests   run the post-activation test         -> {"passed": bool, "detail": "..."}
//	DELETE {base}/v1/configurations/{ref}         take the configuration back; 404 means it is gone
//
// 400, 409 and 422 are the network's definite refusal (domain.ErrRejected); anything else that is
// not a success (unreachable, timeout, 429, 5xx, a refused credential, a malformed answer) is a
// transient error and the command is retried.
type HTTP struct {
	cfg  HTTPConfig
	base string
}

var (
	_ ports.Network       = (*HTTP)(nil)
	_ ports.ServiceTester = (*HTTP)(nil)
)

// NewHTTP returns the adapter, or why the configuration is unusable.
func NewHTTP(cfg HTTPConfig) (*HTTP, error) {
	u, err := url.Parse(cfg.BaseURL)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return nil, errors.New("the NMS base URL must be an http or https URL")
	}
	if cfg.Token != "" && u.Scheme == "http" && !loopback(u.Hostname()) {
		return nil, errors.New("the NMS base URL must be https when a token is configured: the token would travel in clear text")
	}
	for name, d := range map[string]time.Duration{"apply": cfg.ApplyTimeout, "test": cfg.TestTimeout, "rollback": cfg.RollbackTimeout} {
		if d <= 0 {
			return nil, fmt.Errorf("the NMS %s timeout must be positive", name)
		}
	}
	if cfg.Attempts < 1 {
		return nil, errors.New("the NMS attempts per call must be at least 1")
	}
	if cfg.Client == nil {
		cfg.Client = &http.Client{}
	}
	return &HTTP{cfg: cfg, base: strings.TrimRight(cfg.BaseURL, "/")}, nil
}

// loopback reports whether the host is this machine, where a token does not cross a network.
func loopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// segment escapes a value for use as one path segment, or says why it cannot be: url.PathEscape
// keeps "." and "..", which would move the request to another path, and an empty value would
// address the collection itself. The refusal is definite: retrying cannot change it.
func segment(what, v string) (string, error) {
	if v == "" || v == "." || v == ".." {
		return "", fmt.Errorf("%w: the %s %q cannot be used in a request path", domain.ErrRejected, what, v)
	}
	return url.PathEscape(v), nil
}

type applyBody struct {
	Profile        string            `json:"profile"`
	Parameters     map[string]string `json:"parameters"`
	ExternalID     string            `json:"externalId"`
	ServiceOrderID string            `json:"serviceOrderId"`
	ItemID         string            `json:"itemId"`
	SagaID         string            `json:"sagaId,omitempty"`
}

// Apply configures the service from the template of its specification.
func (h *HTTP) Apply(ctx context.Context, r domain.ActivationRequest) (string, error) {
	t, ok := h.cfg.Templates[r.SpecificationID]
	if !ok {
		return "", fmt.Errorf("%w: no configuration template for service specification %s", domain.ErrRejected, r.SpecificationID)
	}
	params := make(map[string]string, len(r.Characteristics))
	for _, c := range r.Characteristics {
		name := c.Name
		if renamed, ok := t.Parameters[c.Name]; ok {
			name = renamed
		}
		params[name] = c.Value
	}
	body, _ := json.Marshal(applyBody{Profile: t.Profile, Parameters: params, ExternalID: r.ExternalID,
		ServiceOrderID: r.ServiceOrderID, ItemID: r.ItemID, SagaID: r.SagaID})
	id, err := segment("external id", r.ExternalID)
	if err != nil {
		return "", err
	}
	status, data, err := h.do(ctx, h.cfg.ApplyTimeout, http.MethodPut, "/v1/configurations/"+id, body)
	if err != nil {
		return "", err
	}
	switch {
	case status == http.StatusOK || status == http.StatusCreated:
		var out struct {
			Ref string `json:"ref"`
		}
		if json.Unmarshal(data, &out) != nil || out.Ref == "" || out.Ref == "." || out.Ref == ".." || len(out.Ref) > maxRefLen {
			return "", errors.New("the NMS answered an apply without a usable configuration reference")
		}
		return out.Ref, nil
	case refusal(status):
		return "", fmt.Errorf("%w: %s", domain.ErrRejected, detailOf(data, status))
	}
	return "", unexpected("apply", status)
}

// Test runs the post-activation test on the configuration ref.
func (h *HTTP) Test(ctx context.Context, _ domain.ActivationRequest, ref string) (ports.TestResult, error) {
	seg, err := segment("configuration reference", ref)
	if err != nil {
		return ports.TestResult{}, err
	}
	status, data, err := h.do(ctx, h.cfg.TestTimeout, http.MethodPost, "/v1/configurations/"+seg+"/tests", nil)
	if err != nil {
		return ports.TestResult{}, err
	}
	if status != http.StatusOK {
		return ports.TestResult{}, unexpected("test", status)
	}
	var out struct {
		Passed *bool  `json:"passed"`
		Detail string `json:"detail"`
	}
	if json.Unmarshal(data, &out) != nil || out.Passed == nil {
		return ports.TestResult{}, errors.New("the NMS answered a test without a result")
	}
	return ports.TestResult{Passed: *out.Passed, Detail: out.Detail}, nil
}

// Rollback takes the configuration ref back; a reference the network does not know is already gone.
func (h *HTTP) Rollback(ctx context.Context, ref string) error {
	seg, err := segment("configuration reference", ref)
	if err != nil {
		return err
	}
	status, data, err := h.do(ctx, h.cfg.RollbackTimeout, http.MethodDelete, "/v1/configurations/"+seg, nil)
	if err != nil {
		return err
	}
	switch {
	case status == http.StatusOK || status == http.StatusAccepted || status == http.StatusNoContent || status == http.StatusNotFound:
		return nil
	case refusal(status):
		return fmt.Errorf("%w: %s", domain.ErrRejected, detailOf(data, status))
	}
	return unexpected("rollback", status)
}

// refusal reports whether the status is the network's definite refusal of the request.
func refusal(status int) bool {
	return status == http.StatusBadRequest || status == http.StatusConflict || status == http.StatusUnprocessableEntity
}

func unexpected(op string, status int) error {
	return fmt.Errorf("the NMS answered %s with an unexpected status %d", op, status)
}

// detailOf is the reason of a refusal: the "detail" of the JSON answer, else its status text. It
// is shown to staff, so it is cut to fit a failure reason.
func detailOf(data []byte, status int) string {
	var out struct {
		Detail string `json:"detail"`
	}
	_ = json.Unmarshal(data, &out) // an answer that is not JSON has no detail: the status text stands in
	detail := strings.TrimSpace(strings.Map(func(r rune) rune {
		if r < ' ' {
			return ' '
		}
		return r
	}, out.Detail))
	if detail == "" {
		detail = strings.ToLower(http.StatusText(status))
	}
	return domain.Truncate(detail, 200)
}

// do sends one request within the deadline, trying again after a transient failure (a connection
// error, a timeout of one attempt, 408, 429 or a 5xx answer) up to the configured attempts. It
// returns the status and body of the first answer that is not transient, or an error when the
// attempts or the deadline ran out; that error never wraps domain.ErrRejected.
func (h *HTTP) do(ctx context.Context, timeout time.Duration, method, path string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var last error
	backoff := h.cfg.Backoff
	for attempt := 1; attempt <= h.cfg.Attempts; attempt++ {
		if attempt > 1 {
			select {
			case <-ctx.Done():
				return 0, nil, fmt.Errorf("the NMS call ran out of time: %w", errors.Join(ctx.Err(), last))
			case <-time.After(backoff):
			}
			backoff *= 2
		}
		status, data, err := h.once(ctx, method, path, body)
		switch {
		case err != nil:
			last = err
		case status == http.StatusRequestTimeout || status == http.StatusTooManyRequests || status >= 500:
			last = unexpected(strings.ToLower(method), status)
		default:
			return status, data, nil
		}
	}
	return 0, nil, fmt.Errorf("the NMS could not be asked: %w", last)
}

// once sends the request a single time. A transport error is reduced to its cause so that the URL
// is not repeated in a log line or in a failure reason.
func (h *HTTP) once(ctx context.Context, method, path string, body []byte) (int, []byte, error) {
	// The method is a constant and the URL was validated and its path escaped: building cannot fail.
	req, _ := http.NewRequestWithContext(ctx, method, h.base+path, bytes.NewReader(body))
	req.Header.Set("Accept", "application/json")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	if h.cfg.Token != "" {
		req.Header.Set("Authorization", "Bearer "+h.cfg.Token)
	}
	resp, err := h.cfg.Client.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err
		}
		return 0, nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, data, nil
}
