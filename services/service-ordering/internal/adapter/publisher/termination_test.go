package publisher_test

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/adapter/publisher"
	"tmf/services/service-ordering/internal/core/domain"
)

// terminationOfPO1 is the service order of delete items for the product sold by order "po-1".
func terminationOfPO1(external string) domain.OrderRequest {
	return domain.OrderRequest{ExternalID: external, OrderID: external, SagaID: "saga-t", CustomerID: "cust-1", Items: []domain.ItemRequest{
		{ID: "1.1", Action: domain.ActionDelete, ProductOrderItemID: "1", OfferingID: "PO_FIBER", SpecificationID: "CFS_HSI",
			SpecificationType: "CustomerFacingServiceSpecification", Terminates: &domain.Target{OrderID: "po-1", ItemID: "i1.1"}},
		{ID: "1.2", Action: domain.ActionDelete, ProductOrderItemID: "1", OfferingID: "PO_FIBER", SpecificationID: "RFS_GPON",
			Terminates: &domain.Target{OrderID: "po-1", ItemID: "i1.2"}},
	}}
}

func TestTermination_DeactivatesTheServiceReleasesItsResourcesAndCompletes(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
	sold, _, err := f.uc.CreateOrder(userCtx(), request("po-1"))
	require.NoError(t, err)
	f.pass(t, sold.ID)
	soldActivation := f.activations(t, sold.ID)[0]
	soldRequest := f.requests(t, sold.ID)[0]

	o, created, err := f.uc.CreateOrder(userCtx(), terminationOfPO1("term-1"))

	require.NoError(t, err)
	require.True(t, created)
	assert.Equal(t, domain.StateInProgress, o.State)
	stored := f.order(t, o.ID)
	assert.Equal(t, domain.ActionDelete, stored.Items[1].Action)
	assert.Equal(t, &domain.Target{OrderID: "po-1", ItemID: "i1.2"}, stored.Items[1].Terminates, "the target is stored with the item")
	assert.True(t, stored.IsTermination())
	cmds := f.commandsOf(t, domain.CmdServiceDeactivationCreate)
	require.Len(t, cmds, 1)
	assert.JSONEq(t, `{"externalId":"`+o.ID+`:1.2","serviceOrderId":"`+o.ID+`","itemId":"1.2","sagaId":"saga-t",
		"activationExternalId":"`+soldActivation.ExternalID+`","serviceSpecification":{"id":"RFS_GPON"}}`, cmds[0])
	assert.Empty(t, f.commandsOf(t, domain.CmdServiceActivationCreate)[1:], "no activation for a delete order")
	acts := f.activations(t, o.ID)
	require.Len(t, acts, 1)
	assert.Equal(t, domain.ActivationRequested, acts[0].State)
	events := f.commandsOf(t, domain.EvtServiceOrderStateChanged)
	var last struct {
		ServiceOrder struct {
			Items []struct {
				Action     string                           `json:"action"`
				Terminates struct{ OrderID, ItemID string } `json:"terminates"`
			} `json:"serviceOrderItem"`
		} `json:"serviceOrder"`
	}
	require.NoError(t, json.Unmarshal([]byte(events[len(events)-1]), &last))
	assert.Equal(t, "delete", last.ServiceOrder.Items[0].Action)
	assert.Equal(t, "po-1", last.ServiceOrder.Items[0].Terminates.OrderID)
	assert.Equal(t, "i1.1", last.ServiceOrder.Items[0].Terminates.ItemID)
	assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCancel), "released only once the service is down")

	require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{
		ExternalID: acts[0].ExternalID, State: domain.ActivationCompleted, Deactivation: true}))

	assert.Equal(t, domain.StateCompleted, f.order(t, o.ID).State)
	cancels := f.commandsOf(t, domain.CmdResourceOrderCancel)
	require.Len(t, cancels, 1)
	assert.JSONEq(t, `{"resourceOrder":{"externalId":"`+soldRequest.ExternalID+`"},"cancellationReason":"the product was terminated"}`, cancels[0])
	assert.Equal(t, domain.RequestReleased, f.requests(t, sold.ID)[0].State)
	assert.Equal(t, domain.StateCompleted, f.order(t, sold.ID).State, "the sold order stays as it was")
}

func TestTermination_ADeactivationThatFailsFailsTheOrderAndKeepsTheResources(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())
	sold, _, err := f.uc.CreateOrder(userCtx(), request("po-1"))
	require.NoError(t, err)
	f.pass(t, sold.ID)
	o, _, err := f.uc.CreateOrder(userCtx(), terminationOfPO1("term-1"))
	require.NoError(t, err)

	require.NoError(t, f.uc.ApplyActivationResult(userCtx(), domain.ActivationResult{
		ExternalID: f.activations(t, o.ID)[0].ExternalID, State: domain.ActivationFailed, Reason: "NMS refused", Deactivation: true}))

	got := f.order(t, o.ID)
	assert.Equal(t, domain.StateFailed, got.State)
	assert.Equal(t, "service deactivation failed: NMS refused", got.Reason)
	assert.Empty(t, f.commandsOf(t, domain.CmdResourceOrderCancel))
	assert.Equal(t, domain.RequestCompleted, f.requests(t, sold.ID)[0].State)
}

func TestTermination_OfAnUnknownServiceOrderFailsWithTheReason(t *testing.T) {
	f := allocatingFlow(newDB(t), publisher.NewOutboxPublisher())

	o, _, err := f.uc.CreateOrder(userCtx(), terminationOfPO1("term-1"))

	require.NoError(t, err)
	assert.Equal(t, domain.StateFailed, o.State)
	assert.Equal(t, domain.StateFailed, f.order(t, o.ID).State)
	assert.Contains(t, f.order(t, o.ID).Reason, "the service order of product order po-1 does not exist")
	assert.Empty(t, f.commandsOf(t, domain.CmdServiceDeactivationCreate))
}
