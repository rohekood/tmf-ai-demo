// Package rpc reads the product catalog over RabbitMQ request-reply, through the queries the
// catalog already answers (query.catalog.offering.list, query.catalog.category.list). The
// service declares no queue of its own: replies come back on the RPC client's direct reply-to.
package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"tmf/services/product-configurator/internal/core/domain"
	"tmf/services/product-configurator/internal/core/ports"
)

// Exchange and routing keys of the queries (bound in scripts/rabbitmq/definitions.json).
const (
	CatalogExchange = "catalog_events"

	queryOfferingList = "query.catalog.offering.list"
	queryCategoryList = "query.catalog.category.list"
	statusActive      = "Active"
)

// Timeout bounds one query: a catalog that does not answer must not hang the HTTP request.
const Timeout = 5 * time.Second

// Requester sends a request to an exchange and waits for the reply (rabbitmq.RPCClient).
type Requester interface {
	RequestToExchange(ctx context.Context, exchange, routingKey string, payload any) ([]byte, error)
}

// call sends one query and decodes the reply into out. An error envelope
// (`{"error": ..., "code": ...}`) is a dependency failure whose message is not carried: it is
// the other service's text.
func call(ctx context.Context, r Requester, key string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	body, err := r.RequestToExchange(ctx, CatalogExchange, key, struct{}{})
	if err != nil {
		return fmt.Errorf("%w: %s: %w", domain.ErrDependency, key, err)
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '{' {
		var env struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if json.Unmarshal(trimmed, &env) == nil && env.Error != "" {
			return fmt.Errorf("%w: %s: error reply %q", domain.ErrDependency, key, env.Code)
		}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: %s: unreadable reply: %w", domain.ErrDependency, key, err)
	}
	return nil
}

// Catalog reads the offerings and their category names.
type Catalog struct {
	r   Requester
	now func() time.Time
}

var _ ports.Catalog = (*Catalog)(nil)

// NewCatalog returns a Catalog over r; now is the clock that decides whether an offering is
// inside its validity period.
func NewCatalog(r Requester, now func() time.Time) *Catalog { return &Catalog{r: r, now: now} }

type rawOffering struct {
	ID              string   `json:"id"`
	Name            string   `json:"name"`
	LifecycleStatus string   `json:"lifecycleStatus"`
	IsSellable      bool     `json:"isSellable"`
	CategoryIDs     []string `json:"categoryIds"`
	ValidFor        struct {
		Start *time.Time `json:"startDateTime"`
		End   *time.Time `json:"endDateTime"`
	} `json:"validFor"`
}

// Offerings lists every offering with the names of its categories. An offering is available when
// it is Active, sellable and inside its validity period.
func (c *Catalog) Offerings(ctx context.Context) ([]domain.Offering, error) {
	var raws []rawOffering
	if err := call(ctx, c.r, queryOfferingList, &raws); err != nil {
		return nil, err
	}
	var cats []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := call(ctx, c.r, queryCategoryList, &cats); err != nil {
		return nil, err
	}
	names := make(map[string]string, len(cats))
	for _, cat := range cats {
		names[cat.ID] = cat.Name
	}
	now := c.now()
	out := make([]domain.Offering, 0, len(raws))
	for _, r := range raws {
		o := domain.Offering{ID: r.ID, Name: r.Name}
		for _, id := range r.CategoryIDs {
			if name, ok := names[id]; ok {
				o.Categories = append(o.Categories, name)
			}
		}
		o.Available = r.LifecycleStatus == statusActive && r.IsSellable &&
			(r.ValidFor.Start == nil || !now.Before(*r.ValidFor.Start)) &&
			(r.ValidFor.End == nil || now.Before(*r.ValidFor.End))
		out = append(out, o)
	}
	return out, nil
}
