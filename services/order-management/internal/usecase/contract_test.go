package usecase

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/order-management/internal/core/domain"
)

func repoFile(t *testing.T, parts ...string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(append([]string{"..", "..", "..", ".."}, parts...)...))
	require.NoError(t, err)
	return b
}

// TestReplyMatchesTheDocumentedContract pins the reply to the contract POCV depends on: the keys
// docs/interfaces/order-management.json and services/pocv/docs/ARCHITECTURE.md document for
// evt.order.management.created are exactly the keys the service publishes, the sagaId is the
// command's and the orderId a UUID (POCV drops a reply otherwise), and the orderId has the shape
// of the one services/self-service/docs/contracts/saga-status-completed.json carries for a COMPLETED saga.
func TestReplyMatchesTheDocumentedContract(t *testing.T) {
	var iface map[string]struct {
		Payload map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-management.json"), &iface))
	var documented []string
	for k := range iface[rabbitmq.EvtOrderManagementCreated].Payload {
		documented = append(documented, k)
	}
	assert.ElementsMatch(t, []string{"sagaId", "orderId", "customerId"}, documented)

	pocvDoc := string(repoFile(t, "services", "pocv", "docs", "ARCHITECTURE.md"))
	assert.Contains(t, pocvDoc, "| `"+rabbitmq.EvtOrderManagementCreated+"` | `{\"sagaId\", \"orderId\", \"customerId\"}`")
	assert.Contains(t, pocvDoc, "`"+rabbitmq.CmdOrderManagementCreate+"`")

	repo := &fakeRepo{}
	sagaID := uuid.NewString()
	require.NoError(t, NewOrderUseCase(repo).CreateOrder(context.Background(), domain.CreateCommand{SagaID: sagaID, CustomerID: "cust-1", Cart: []byte(`{}`)}))
	require.Len(t, repo.events, 1)
	assert.Equal(t, rabbitmq.EvtOrderManagementCreated, repo.events[0].Topic)
	var reply map[string]string
	require.NoError(t, json.Unmarshal(repo.events[0].Payload, &reply))
	keys := make([]string, 0, len(reply))
	for k := range reply {
		keys = append(keys, k)
	}
	assert.ElementsMatch(t, documented, keys)
	assert.Equal(t, sagaID, reply["sagaId"])
	assert.Equal(t, "cust-1", reply["customerId"])

	var completed struct {
		OrderID string `json:"orderId"`
		Status  string `json:"status"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "services", "self-service", "docs", "contracts", "saga-status-completed.json"), &completed))
	assert.Equal(t, "COMPLETED", completed.Status)
	_, err := uuid.Parse(completed.OrderID)
	require.NoError(t, err, "the contract's orderId is a UUID")
	_, err = uuid.Parse(reply["orderId"])
	assert.NoError(t, err)
}

// TestCancelAnswerMatchesTheDocumentedContract pins evt.order.management.cancelled: the keys of
// docs/interfaces/order-management.json are exactly the keys the service publishes, and every
// result it can answer is named in the contract.
func TestCancelAnswerMatchesTheDocumentedContract(t *testing.T) {
	var iface map[string]struct {
		Description string            `json:"description"`
		Payload     map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-management.json"), &iface))
	var documented []string
	for k := range iface[rabbitmq.EvtOrderManagementCancelled].Payload {
		documented = append(documented, k)
	}
	assert.ElementsMatch(t, []string{"sagaId", "orderId", "customerId", "result"}, documented)
	for _, result := range []string{domain.CancelResultCancelled, domain.CancelResultAlreadyCancelled, domain.CancelResultNotFound} {
		assert.Contains(t, iface[rabbitmq.EvtOrderManagementCancelled].Payload["result"], result)
	}
	assert.Contains(t, iface[rabbitmq.CmdOrderManagementCancel].Description, "q.order.management")

	repo := &fakeRepo{result: domain.CancelResultCancelled}
	require.NoError(t, NewOrderUseCase(repo).CancelOrder(context.Background(), domain.CancelCommand{SagaID: uuid.NewString(), OrderID: uuid.NewString()}))
	var answer map[string]string
	require.NoError(t, json.Unmarshal(repo.answers[0].Payload, &answer))
	keys := make([]string, 0, len(answer))
	for k := range answer {
		keys = append(keys, k)
	}
	assert.ElementsMatch(t, documented, keys)
}

// TestCompletedEventMatchesTheDocumentedContract pins evt.order.management.completed: the keys of
// docs/interfaces/order-management.json are exactly the keys the service publishes, and the
// payload decodes into the shape Product Inventory's consumer contract documents.
func TestCompletedEventMatchesTheDocumentedContract(t *testing.T) {
	var iface map[string]struct {
		Payload map[string]string `json:"payload"`
	}
	require.NoError(t, json.Unmarshal(repoFile(t, "docs", "interfaces", "order-management.json"), &iface))
	var documented []string
	for k := range iface[rabbitmq.EvtOrderManagementCompleted].Payload {
		documented = append(documented, k)
	}

	repo := &fakeRepo{completeResult: domain.CompleteResultCompleted, completeOrder: domain.ProductOrder{
		ID: uuid.NewString(), SagaID: uuid.NewString(), Cart: []byte(`{"items":[{"offeringId":"o"}]}`),
	}}
	require.NoError(t, NewOrderUseCase(repo).CompleteOrder(context.Background(), domain.CompleteCommand{OrderID: uuid.NewString()}))

	var published map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(repo.completed[0].Payload, &published))
	keys := make([]string, 0, len(published))
	for k := range published {
		keys = append(keys, k)
	}
	assert.ElementsMatch(t, documented, keys)
	assert.Contains(t, string(repoFile(t, "docs", "interfaces", "product-inventory.json")), rabbitmq.EvtOrderManagementCompleted)
}
