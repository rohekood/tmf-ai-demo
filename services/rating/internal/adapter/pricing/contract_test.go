package pricing_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/adapter/pricing"
	"tmf/services/rating/internal/core/domain"
)

// twoDecimals is the money format the contract promises: a JSON number with exactly two decimals.
var twoDecimals = regexp.MustCompile(`^\d+\.\d{2}$`)

// cents reads a contract amount without any of Rating's own parsing: "12.50" is 1250.
func cents(t *testing.T, n json.Number) int64 {
	t.Helper()
	require.Regexp(t, twoDecimals, n.String(), "the contract's money has exactly two decimals")
	v, err := strconv.ParseInt(strings.Replace(n.String(), ".", "", 1), 10, 64)
	require.NoError(t, err)
	return v
}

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

	var rated int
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

			// And the answer the client accepts must be one the charge accepts: a number format
			// that decodes here but that domain.RateUsage refuses (it would answer 502 to every
			// usage record) fails this case, not production. The expected cents are read from
			// the fixture's text, not from Rating's parser.
			now := time.Date(2026, 12, 31, 8, 0, 0, 0, time.UTC)
			record := domain.UsageRecord{ID: "33333333-3333-4333-8333-333333333333", CustomerID: req.CustomerID,
				OfferingID: req.OfferingID, Type: req.UsageType, Quantity: req.Quantity, Date: date}
			require.NoError(t, record.Validate())
			charge, err := domain.RateUsage(record, a, now)
			require.NoError(t, err)
			net, tax := cents(t, want.NetAmount), cents(t, want.TaxAmount)
			assert.Equal(t, net, charge.Net)
			assert.Equal(t, tax, charge.Tax)
			assert.Equal(t, want.Currency, charge.Currency)
			assert.Equal(t, record.Quantity, charge.Quantity)
			assert.Equal(t, domain.TypeUsage, charge.Type)
			rate, err := strconv.ParseFloat(want.TaxRate.String(), 64)
			require.NoError(t, err)
			if net == 0 {
				// A free usage is stored as a zero charge that is already billed.
				assert.True(t, charge.Free())
				assert.Zero(t, charge.Gross)
				assert.Equal(t, "0.0000", charge.TaxRate)
				assert.True(t, charge.Billed)
			} else {
				assert.Equal(t, net+tax, charge.Gross)
				assert.Equal(t, strconv.FormatFloat(rate, 'f', 4, 64), charge.TaxRate)
				assert.False(t, charge.Billed)
			}
			rated++
		})
	}
	// A fixture with no priced case would let the loop above pass without rating anything.
	assert.GreaterOrEqual(t, rated, 3, "the contract's 200 cases were not all rated")
}
