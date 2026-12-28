// Package channel delivers notifications. The first slice has the mock channel only.
package channel

import (
	"context"
	"log/slog"

	"tmf/services/customer-engagement/internal/core/domain"
	"tmf/services/customer-engagement/internal/core/ports"
)

// Log is the mock channel: it "sends" by writing a redacted summary to the log, the message id,
// its type and the opaque customer id and the order or bill id. The subject and the content are not logged, and
// the service holds no name, address or phone number to log in the first place.
type Log struct{ logger *slog.Logger }

// NewLog returns the mock channel logging to logger.
func NewLog(logger *slog.Logger) *Log { return &Log{logger: logger} }

var _ ports.Channel = (*Log)(nil)

// Send writes the summary; it cannot fail.
func (c *Log) Send(ctx context.Context, m domain.Message) error {
	refKey, refID := m.Ref()
	c.logger.InfoContext(ctx, "notification sent", "channel", m.ChannelType, "messageId", m.ID,
		"type", m.Type, "customerId", m.CustomerID, refKey, refID)
	return nil
}
