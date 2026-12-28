package channel_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/customer-engagement/internal/adapter/channel"
	"tmf/services/customer-engagement/internal/core/domain"
)

func TestLog_SendWritesARedactedSummary(t *testing.T) {
	var buf bytes.Buffer
	m := domain.NewMessage(domain.TypeOrderCompleted, "cust-1", "8a6c4a39-3a52-44f7-9d9c-8c1d6c0a8f11", time.Now())

	require.NoError(t, channel.NewLog(slog.New(slog.NewJSONHandler(&buf, nil))).Send(context.Background(), m))

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	assert.Equal(t, "notification sent", line["msg"])
	assert.Equal(t, "log", line["channel"])
	assert.Equal(t, m.ID, line["messageId"])
	assert.Equal(t, "orderCompleted", line["type"])
	assert.Equal(t, "cust-1", line["customerId"])
	assert.Equal(t, m.OrderID, line["orderId"])
	assert.NotContains(t, buf.String(), m.Subject, "the text of the message is not logged")
	assert.NotContains(t, buf.String(), m.Content)
}

func TestLog_SendNamesTheBillOfABillNotificationAndLogsNoText(t *testing.T) {
	var buf bytes.Buffer
	billID := "5b0c4a39-3a52-44f7-9d9c-8c1d6c0a8f22"
	m := domain.NewBillMessage(domain.BillEvent{
		BillID: billID, CustomerID: "cust-1", Period: "2026-12", Currency: "EUR", Gross: "12.00", AmountDue: "12.00",
		BillDate: "2026-12-25T10:00:00Z",
	}, time.Now())

	require.NoError(t, channel.NewLog(slog.New(slog.NewJSONHandler(&buf, nil))).Send(context.Background(), m))

	var line map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &line))
	assert.Equal(t, "billIssued", line["type"])
	assert.Equal(t, billID, line["billId"])
	assert.NotContains(t, line, "orderId")
	assert.NotContains(t, buf.String(), "12.00", "the amounts are in the content, which is not logged")
	assert.NotContains(t, buf.String(), m.Content)
}
