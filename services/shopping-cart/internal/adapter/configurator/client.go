// Package configurator is the cart's HTTP client for the Product Configurator's
// checkProductConfiguration (services/product-configurator/docs/ARCHITECTURE.md s.2 and s.3).
package configurator

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/ports"
)

// checkPath is the configurator's check endpoint, relative to its base URL.
const checkPath = "/tmf-api/productConfigurationManagement/v4/checkProductConfiguration"

// DefaultTimeout bounds one check. The consumer retries a missing verdict a few times, serially, so
// without a breaker a down configurator would hold the cart command queue for about 3.5s per add
// when refused and about 15.5s when hanging (3s x 4 attempts plus backoff). The queue is one serial
// consumer per replica, so every customer's cart commands on that replica would wait, not only the
// add. The circuit breaker (below) bounds that.
const DefaultTimeout = 3 * time.Second

// Circuit breaker defaults. After DefaultBreakerThreshold consecutive checks without a verdict the
// client fails fast (no HTTP call, ports.ErrConfiguratorUnavailable) for DefaultBreakerCooldown,
// then lets one check through as a probe: a verdict closes the breaker, no verdict keeps it open for
// another cooldown. So a hanging configurator costs the queue one burst of about threshold x
// DefaultTimeout (9s) once per cooldown, not 15.5s per add.
const (
	DefaultBreakerThreshold = 3
	DefaultBreakerCooldown  = 15 * time.Second
)

// maxResponseBytes bounds how much of an answer is read.
const maxResponseBytes = 1 << 20

// Client implements ports.ConfigurationChecker over HTTP.
type Client struct {
	url  string
	http *http.Client

	now       func() time.Time
	threshold int
	cooldown  time.Duration

	mu        sync.Mutex
	failures  int       // consecutive checks without a verdict
	openUntil time.Time // while failures >= threshold: no call before this instant
}

// ClientOption tunes NewClient.
type ClientOption func(*Client)

// WithBreaker sets how many consecutive checks without a verdict open the circuit breaker, and for
// how long it stays open before a probe is let through.
func WithBreaker(threshold int, cooldown time.Duration) ClientOption {
	return func(c *Client) { c.threshold, c.cooldown = threshold, cooldown }
}

// WithClock replaces the breaker's clock (tests).
func WithClock(now func() time.Time) ClientOption {
	return func(c *Client) { c.now = now }
}

// NewClient returns a client for the configurator at baseURL (for example
// http://product-configurator:8080), giving up on a check after timeout.
func NewClient(baseURL string, timeout time.Duration, opts ...ClientOption) *Client {
	c := &Client{
		url: strings.TrimRight(baseURL, "/") + checkPath, http: &http.Client{Timeout: timeout},
		now: time.Now, threshold: DefaultBreakerThreshold, cooldown: DefaultBreakerCooldown,
	}
	for _, o := range opts {
		o(c)
	}
	return c
}

// allow reports whether a check may call the configurator. Closed: always. Open (threshold
// consecutive failures): not until the cooldown has passed, then one probe at a time per cooldown.
func (c *Client) allow() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.failures < c.threshold {
		return true
	}
	if c.now().Before(c.openUntil) {
		return false
	}
	c.openUntil = c.now().Add(c.cooldown)
	return true
}

// record notes the outcome of a call: a verdict (or any answer showing the service is up) closes the
// breaker, no verdict counts toward opening it.
func (c *Client) record(answered bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if answered {
		c.failures = 0
		return
	}
	c.failures++
	if c.failures >= c.threshold {
		c.openUntil = c.now().Add(c.cooldown)
	}
}

type checkRequest struct {
	ConfigurationItem []requestItem `json:"configurationItem"`
}

type requestItem struct {
	ProductOffering struct {
		ID string `json:"id"`
	} `json:"productOffering"`
	Quantity int `json:"quantity"`
}

type checkResponse struct {
	State     string `json:"state"`
	Violation []struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	} `json:"violation"`
}

// Check implements ports.ConfigurationChecker. Only a 200 with state "valid" is a yes. Everything
// else that is not a refusal is "no verdict" (ports.ErrConfiguratorUnavailable): a transport
// error, a timeout, a 5xx and an answer that cannot be read are retryable; a 4xx is permanent
// (the configurator rejects the request itself, retrying sends the same one).
func (c *Client) Check(ctx context.Context, lines []ports.ConfigurationLine) error {
	if !c.allow() {
		return noVerdict("circuit open after %d consecutive checks without a verdict, not calling the configurator", c.threshold)
	}
	err := c.check(ctx, lines)
	// A caller giving up (its ctx done) says nothing about the configurator.
	if ctx.Err() == nil {
		c.record(!errors.Is(err, ports.ErrConfiguratorUnavailable) || rabbitmq.IsPermanent(err))
	}
	return err
}

func (c *Client) check(ctx context.Context, lines []ports.ConfigurationLine) error {
	req := checkRequest{ConfigurationItem: make([]requestItem, 0, len(lines))}
	for _, l := range lines {
		var it requestItem
		it.ProductOffering.ID, it.Quantity = l.OfferingID, l.Quantity
		req.ConfigurationItem = append(req.ConfigurationItem, it)
	}
	body, _ := json.Marshal(req)

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return noVerdict("building the request: %v", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	resp, err := c.http.Do(httpReq)
	if err != nil {
		return noVerdict("%v", err)
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBytes))
		err := noVerdict("status %d", resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 {
			return rabbitmq.Permanent(err)
		}
		return err
	}
	var out checkResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&out); err != nil {
		return noVerdict("unreadable answer: %v", err)
	}
	switch out.State {
	case "valid":
		return nil
	case "invalid":
		invalid := &ports.ConfigurationInvalidError{}
		for _, v := range out.Violation {
			invalid.Violations = append(invalid.Violations, ports.ConfigurationViolation{Code: v.Code, Message: v.Message})
		}
		return invalid
	}
	return noVerdict("unknown state %q", out.State)
}

func noVerdict(format string, args ...any) error {
	return fmt.Errorf("%w: %s", ports.ErrConfiguratorUnavailable, fmt.Sprintf(format, args...))
}
