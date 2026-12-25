// Package rpc reads the product catalog and the customer over RabbitMQ request-reply, through
// the queries those services already answer (query.catalog.offering.list,
// query.catalog.category.list, query.customer.get). The service declares no queue of its own:
// replies come back on the RPC client's direct reply-to.
package rpc

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"time"

	"tmf/services/recommendation/internal/core/domain"
	"tmf/services/recommendation/internal/core/ports"
)

// Exchanges and routing keys of the queries (bound in scripts/rabbitmq/definitions.json).
const (
	CatalogExchange  = "catalog_events"
	CustomerExchange = "customer.events"

	queryOfferingList  = "query.catalog.offering.list"
	queryCategoryList  = "query.catalog.category.list"
	queryCustomerGet   = "query.customer.get"
	codeNotFound       = "NOT_FOUND"
	statusActiveOffer  = "Active"
	priceTypeRecurring = "recurring"
)

// Timeout bounds one query: a service that does not answer must not hang the HTTP request.
const Timeout = 5 * time.Second

// Requester sends a request to an exchange and waits for the reply (rabbitmq.RPCClient).
type Requester interface {
	RequestToExchange(ctx context.Context, exchange, routingKey string, payload any) ([]byte, error)
}

// call sends one query and decodes the reply into out. A reply that is an error envelope
// (`{"error": ..., "code": ...}`) comes back as *replyError.
func call(ctx context.Context, r Requester, exchange, key string, payload, out any) error {
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	body, err := r.RequestToExchange(ctx, exchange, key, payload)
	if err != nil {
		return fmt.Errorf("%w: %s: %w", domain.ErrDependency, key, err)
	}
	if trimmed := bytes.TrimSpace(body); len(trimmed) > 0 && trimmed[0] == '{' {
		var env struct {
			Error string `json:"error"`
			Code  string `json:"code"`
		}
		if json.Unmarshal(trimmed, &env) == nil && env.Error != "" {
			return &replyError{key: key, code: env.Code}
		}
	}
	if err := json.Unmarshal(body, out); err != nil {
		return fmt.Errorf("%w: %s: unreadable reply: %w", domain.ErrDependency, key, err)
	}
	return nil
}

// replyError is an error reply of the queried service. The message is not kept: it is the other
// service's text, and only the code decides anything here.
type replyError struct{ key, code string }

func (e *replyError) Error() string {
	return fmt.Sprintf("%v: %s: error reply %q", domain.ErrDependency, e.key, e.code)
}

func (e *replyError) Unwrap() error { return domain.ErrDependency }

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
	Prices []struct {
		PriceType string `json:"priceType"`
		Price     struct {
			Value float64 `json:"value"`
			Unit  string  `json:"unit"`
		} `json:"price"`
	} `json:"productOfferingPrice"`
}

// Offerings lists every offering with the names of its categories. An offering is available when
// it is Active, sellable and inside its validity period.
func (c *Catalog) Offerings(ctx context.Context) ([]domain.Offering, error) {
	var raws []rawOffering
	if err := call(ctx, c.r, CatalogExchange, queryOfferingList, struct{}{}, &raws); err != nil {
		return nil, err
	}
	var cats []struct {
		ID   string `json:"id"`
		Name string `json:"name"`
	}
	if err := call(ctx, c.r, CatalogExchange, queryCategoryList, struct{}{}, &cats); err != nil {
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
		o.Recurring, o.Currency, o.Priced = price(r)
		o.Available = r.LifecycleStatus == statusActiveOffer && r.IsSellable &&
			(r.ValidFor.Start == nil || !now.Before(*r.ValidFor.Start)) &&
			(r.ValidFor.End == nil || now.Before(*r.ValidFor.End))
		out = append(out, o)
	}
	return out, nil
}

// price is the first recurring price, else the first price (Pricing reads a one-time-only
// offering as its unit price the same way). The bool is false when the offering has no price at
// all: that is "unpriced", which the rules skip, not a price of zero.
func price(r rawOffering) (float64, string, bool) {
	for _, p := range r.Prices {
		if p.PriceType == priceTypeRecurring {
			return p.Price.Value, p.Price.Unit, true
		}
	}
	if len(r.Prices) > 0 {
		return r.Prices[0].Price.Value, r.Prices[0].Price.Unit, true
	}
	return 0, "", false
}

// Customers reads a customer's tier and status from Customer Management.
type Customers struct{ r Requester }

var _ ports.Customers = (*Customers)(nil)

// NewCustomers returns Customers over r.
func NewCustomers(r Requester) *Customers { return &Customers{r: r} }

// Customer asks query.customer.get; a NOT_FOUND reply is domain.ErrCustomerNotFound.
func (c *Customers) Customer(ctx context.Context, id string) (domain.Customer, error) {
	var reply struct {
		ID     string `json:"id"`
		Tier   string `json:"tier"`
		Status string `json:"status"`
	}
	err := call(ctx, c.r, CustomerExchange, queryCustomerGet, map[string]string{"customerId": id}, &reply)
	if re, ok := err.(*replyError); ok && re.code == codeNotFound {
		return domain.Customer{}, domain.ErrCustomerNotFound
	}
	if err != nil {
		return domain.Customer{}, err
	}
	return domain.Customer{ID: reply.ID, Tier: reply.Tier, Status: reply.Status}, nil
}
