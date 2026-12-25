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
