// Package configurator is the cart's HTTP client for the Product Configurator's
// checkProductConfiguration (services/product-configurator/docs/ARCHITECTURE.md s.2 and s.3).
package configurator

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"tmf/pkg/rabbitmq"
	"tmf/services/shopping-cart/internal/core/ports"
)

// checkPath is the configurator's check endpoint, relative to its base URL.
const checkPath = "/tmf-api/productConfigurationManagement/v4/checkProductConfiguration"

// DefaultTimeout bounds one check. The consumer retries a missing verdict a few times, serially, so
// the timeout is short: a down configurator holds the cart command queue for about 3.5s per add when
// refused and about 15.5s when hanging (3s x 4 attempts plus backoff). The queue is one serial
// consumer per replica, so every customer's cart commands on that replica wait, not only the add.
const DefaultTimeout = 3 * time.Second

// maxResponseBytes bounds how much of an answer is read.
const maxResponseBytes = 1 << 20

// Client implements ports.ConfigurationChecker over HTTP.
type Client struct {
	url  string
	http *http.Client
}

// NewClient returns a client for the configurator at baseURL (for example
// http://product-configurator:8080), giving up on a check after timeout.
func NewClient(baseURL string, timeout time.Duration) *Client {
	return &Client{url: strings.TrimRight(baseURL, "/") + checkPath, http: &http.Client{Timeout: timeout}}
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
