package domain_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
)

const (
	ticketID  = "8f14e45f-ceea-467a-9575-1d1f4b2a2b11"
	productID = "0b8e3a52-5a0e-4f43-9d0c-2f0a4b3c9d01"
	soID      = "c4ca4238-a0b9-4382-8dcc-509a6f75849b"
)

func TestRetryCommand_Validate(t *testing.T) {
	require.NoError(t, domain.RetryCommand{TicketID: ticketID, ServiceOrderID: soID}.Validate())
	for name, c := range map[string]domain.RetryCommand{
		"no ticket":           {ServiceOrderID: soID},
		"ticket not a uuid":   {TicketID: "t-1", ServiceOrderID: soID},
		"no service order":    {TicketID: ticketID},
		"order not canonical": {TicketID: ticketID, ServiceOrderID: "C4CA4238-A0B9-4382-8DCC-509A6F75849B"},
	} {
		t.Run(name, func(t *testing.T) {
			assert.ErrorIs(t, c.Validate(), domain.ErrInvalidRequest)
		})
	}
}

func TestOrder_ProductOrderID(t *testing.T) {
	assert.Equal(t, "p-1", domain.Order{ExternalID: "x", OrderID: "p-1"}.ProductOrderID(), "the orderId names it when set")
	assert.Equal(t, "x", domain.Order{ExternalID: "x"}.ProductOrderID(), "else the externalId is the product order id")
}

func TestRetryExternalID(t *testing.T) {
	assert.Equal(t, productID+":retry:"+ticketID, domain.RetryExternalID(productID, ticketID))
}

func TestOrder_RetryRequest_CopiesTheOrderUnderTheRetryExternalID(t *testing.T) {
	failed := domain.Order{
		ID: soID, ExternalID: productID, OrderID: productID, SagaID: "saga", CustomerID: "cust", State: domain.StateFailed, Reason: "boom",
		Items: []domain.OrderItem{{
			ID: "i1", Action: domain.ActionDelete, Terminates: &domain.Target{OrderID: "o", ItemID: "i"}, ProductOrderItemID: "p1", OfferingID: "off",
			SpecificationID: "S", SpecificationType: "CustomerFacingServiceSpecification", State: domain.StateFailed,
			Characteristics: []domain.Characteristic{{Name: "n", Value: "v"}}, Relationships: []domain.Relationship{{Type: "reliesOn", ItemID: "i2"}},
		}, {ID: "i2", SpecificationID: "T"}},
	}

	r := failed.RetryRequest(ticketID)

	assert.Equal(t, domain.OrderRequest{
		ExternalID: productID + ":retry:" + ticketID, OrderID: productID, SagaID: "saga", CustomerID: "cust",
		Items: []domain.ItemRequest{{
			ID: "i1", Action: domain.ActionDelete, Terminates: &domain.Target{OrderID: "o", ItemID: "i"}, ProductOrderItemID: "p1", OfferingID: "off",
			SpecificationID: "S", SpecificationType: "CustomerFacingServiceSpecification",
			Characteristics: []domain.Characteristic{{Name: "n", Value: "v"}}, Relationships: []domain.Relationship{{Type: "reliesOn", ItemID: "i2"}},
		}, {ID: "i2", SpecificationID: "T"}},
	}, r)
}

func TestOrder_RetryRequest_OfAnOrderWithoutOrderIDNamesTheProductOrder(t *testing.T) {
	r := domain.Order{ExternalID: productID, Items: []domain.OrderItem{{ID: "i", SpecificationID: "S"}}}.RetryRequest(ticketID)
	assert.Equal(t, productID, r.OrderID, "Order Management reads orderId to find the product order")
	assert.Equal(t, productID+":retry:"+ticketID, r.ExternalID)
}

func TestOrder_RetryRequest_OfARetryKeepsTheProductOrder(t *testing.T) {
	first := domain.Order{ExternalID: productID, OrderID: productID, Items: []domain.OrderItem{{ID: "i", SpecificationID: "S"}}}
	second := domain.Order{ExternalID: first.RetryRequest(ticketID).ExternalID, OrderID: productID, Items: first.Items}
	other := "11111111-2222-4333-8444-555555555555"
	assert.Equal(t, productID+":retry:"+other, second.RetryRequest(other).ExternalID, "never <orderId>:retry:<t1>:retry:<t2>")
}
