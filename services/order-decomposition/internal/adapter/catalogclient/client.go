// Package catalogclient reads the service catalog's TMF633 REST API: the initial load of the
// replica. Decomposition itself never calls it (it reads the replica).
package catalogclient

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"

	"tmf/services/order-decomposition/internal/core/domain"
	"tmf/services/order-decomposition/internal/core/ports"
)

const (
	listPath  = "/tmf-api/serviceCatalogManagement/v4/serviceSpecification"
	pageSize  = 500
	timeout   = 10 * time.Second
	maxPages  = 1000
	totalHdr  = "X-Total-Count"
	userAgent = "tmf-order-decomposition"
)

// Client lists the specifications of a service catalog.
type Client struct {
	baseURL string
	http    *http.Client
}

var _ ports.CatalogSource = (*Client)(nil)

// New returns a client of the catalog at baseURL (scheme and host, no path).
func New(baseURL string) *Client {
	return &Client{baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: timeout}}
}

// ListSpecifications pages through GET /serviceSpecification until X-Total-Count is reached.
func (c *Client) ListSpecifications(ctx context.Context) ([]domain.ServiceSpec, error) {
	var specs []domain.ServiceSpec
	for page := 0; page < maxPages; page++ {
		docs, total, err := c.page(ctx, len(specs))
		if err != nil {
			return nil, err
		}
		for _, d := range docs {
			spec, err := d.ToSpec()
			if err != nil {
				return nil, err
			}
			specs = append(specs, spec)
		}
		if len(docs) == 0 || len(specs) >= total {
			return specs, nil
		}
	}
	return nil, fmt.Errorf("service catalog lists more than %d pages", maxPages)
}

func (c *Client) page(ctx context.Context, offset int) ([]domain.SpecDocument, int, error) {
	url := fmt.Sprintf("%s%s?offset=%d&limit=%d", c.baseURL, listPath, offset, pageSize)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", userAgent)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, 0, fmt.Errorf("service catalog answered %s", resp.Status)
	}
	var docs []domain.SpecDocument
	if err := json.NewDecoder(resp.Body).Decode(&docs); err != nil {
		return nil, 0, fmt.Errorf("service catalog answered a body that is not a specification list: %w", err)
	}
	total, err := strconv.Atoi(resp.Header.Get(totalHdr))
	if err != nil {
		return nil, 0, fmt.Errorf("service catalog answered no %s", totalHdr)
	}
	return docs, total, nil
}
