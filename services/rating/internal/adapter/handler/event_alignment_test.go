package handler_test

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/rating/internal/adapter/handler"
	"tmf/services/rating/internal/adapter/publisher"
	"tmf/services/rating/internal/core/domain"
)

// evt.billing.charge.created carries the AppliedCustomerBillingRate the read API returns for the
// same charge: the same fields (the event leaves out nothing the API has but the unit amount
// characteristic), the same values, and the same href (handler.ChargePath). The two are built by
// separate code, so this test keeps them aligned.
func TestChargeCreatedEventIsTheReadAPIResource(t *testing.T) {
	order := newSvc().charge
	usage := domain.Charge{
		ID: "ch-u", CustomerID: "cust-1", OfferingID: "off-1", Type: domain.TypeUsage, Quantity: 500, UnitAmount: 1,
		Net: 5, TaxRate: "0.2000", Tax: 1, Gross: 6, Currency: "EUR", UsageID: "u-1", UsageType: "data",
		UsageDate: charged.Add(-time.Hour), RatedAt: charged,
	}
	onAccount := order
	onAccount.AccountID = "acc-1"
	for name, c := range map[string]domain.Charge{"order charge": order, "usage charge": usage, "charge on a billing account": onAccount} {
		t.Run(name, func(t *testing.T) {
			svc := newSvc()
			svc.charge = c
			rec := get(serve(svc), handler.ChargePath+"/"+c.ID)
			require.Equal(t, http.StatusOK, rec.Code)
			var api map[string]any
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &api))

			var evt map[string]map[string]any
			require.NoError(t, json.Unmarshal(publisher.ChargeCreatedPayload(c), &evt))
			event := evt["appliedCustomerBillingRate"]
			require.NotNil(t, event)

			assert.Equal(t, handler.ChargePath+"/"+c.ID, event["href"])
			assert.Equal(t, keys(api), keys(event), "the event has the fields of the read API's resource")
			for k, v := range api {
				if k == "characteristic" {
					continue
				}
				assert.Equal(t, v, event[k], "%s has the same value in the event and the read API", k)
			}
			apiChars, eventChars := characteristics(api), characteristics(event)
			for name, v := range eventChars {
				assert.Equal(t, apiChars[name], v, "characteristic %s", name)
			}
			delete(apiChars, "unitAmount")
			assert.Equal(t, apiChars, eventChars, "the event names the API's characteristics but the unit amount")
		})
	}
}

func keys(m map[string]any) map[string]bool {
	out := map[string]bool{}
	for k := range m {
		out[k] = true
	}
	return out
}

func characteristics(rate map[string]any) map[string]any {
	out := map[string]any{}
	for _, c := range rate["characteristic"].([]any) {
		m := c.(map[string]any)
		out[m["name"].(string)] = m["value"]
	}
	return out
}
