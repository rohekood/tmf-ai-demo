package pricing_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/adapter/pricing"
	"tmf/services/rating/internal/core/domain"
)

// The contract with Pricing is docs/interfaces/pricing-usage-price.json; Pricing's handler test
// replays the same cases against the real use case, so neither side can change the wire alone.
func TestPriceUsage_SpeaksTheContractSharedWithPricing(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "..", "..", "..", "docs", "interfaces", "pricing-usage-price.json"))
	require.NoError(t, err)
	var doc struct {
		Path  string `json:"path"`
		Cases []struct {
			Name     string          `json:"name"`
			Request  json.RawMessage `json:"request"`
			Status   int             `json:"status"`
			Response json.RawMessage `json:"response"`
		} `json:"cases"`
	}
	require.NoError(t, json.Unmarshal(raw, &doc))
	require.NotEmpty(t, doc.Cases)
	assert.Equal(t, pricing.Path, doc.Path)

	for _, c := range doc.Cases {
		t.Run(c.Name, func(t *testing.T) {
			var req struct {
				CustomerID string `json:"customerId"`
				OfferingID string `json:"offeringId"`
				UsageType  string `json:"usageType"`
				Quantity   int64  `json:"quantity"`
				UsageDate  string `json:"usageDate"`
			}
			require.NoError(t, json.Unmarshal(c.Request, &req))
			date, err := time.Parse(time.RFC3339, req.UsageDate)
			require.NoError(t, err)

			var sent []byte
			cl := client(t, func(w http.ResponseWriter, r *http.Request) {
				sent, _ = io.ReadAll(r.Body)
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(c.Status)
				_, _ = w.Write(c.Response)
			}, tokens{tok: "t"})

			a, err := cl.PriceUsage(context.Background(), domain.UsagePriceQuery{
				CustomerID: req.CustomerID, OfferingID: req.OfferingID, UsageType: req.UsageType, Quantity: req.Quantity, Date: date,
			})

			// What Rating sends is the contract's request, field for field.
			assert.JSONEq(t, string(c.Request), string(bytes.TrimSpace(sent)))
			if c.Status == http.StatusNotFound {
				assert.ErrorIs(t, err, domain.ErrNoUsagePrice)
				return
			}
			require.NoError(t, err)
			var want struct {
				Currency  string      `json:"currency"`
				NetAmount json.Number `json:"netAmount"`
				TaxAmount json.Number `json:"taxAmount"`
				TaxRate   json.Number `json:"taxRate"`
			}
			require.NoError(t, json.Unmarshal(c.Response, &want))
			// What Rating reads is the contract's answer, number text included.
			assert.Equal(t, want.Currency, a.Currency)
			assert.Equal(t, want.NetAmount, *a.NetAmount)
			assert.Equal(t, want.TaxAmount, *a.TaxAmount)
			assert.Equal(t, want.TaxRate, *a.TaxRate)
		})
	}
}
