package handler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"

	"tmf/pkg/rabbitmq"
	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// errMissingReply: a query that names no reply destination can never be answered, however often
// it is redelivered, so it is dead-lettered at once.
var errMissingReply = rabbitmq.Permanent(errors.New("missing replyTo or correlationId in context"))

// RPC answers query.gis.geography.check, the geography query qualification sends to its GIS
// provider. The request and the answer keep the shape mock-gis speaks, so qualification does not
// change when the provider does.
type RPC struct {
	svc       ports.AddressService
	publisher rabbitmq.Publisher
	logger    *slog.Logger
}

// NewRPC wires the handler to the use case and to the publisher of the replies.
func NewRPC(svc ports.AddressService, publisher rabbitmq.Publisher, logger *slog.Logger) *RPC {
	return &RPC{svc: svc, publisher: publisher, logger: logger}
}

// gisRequest is the query: an address, the same fields qualification validates.
type gisRequest struct {
	Address domain.Address `json:"address"`
}

// gisResponse is the answer. Reason is empty when the address is in the footprint.
type gisResponse struct {
	InFootprint bool   `json:"inFootprint"`
	ZoneID      string `json:"zoneId,omitempty"`
	Technology  string `json:"technology,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

// HandleGeographyCheck replies on the caller's reply queue: in the footprint with its zone and
// technology, or not in it with the reason (an invalid address is not in the footprint). A
// payload that is not valid JSON is answered as an invalid address. A failure to look the address
// up or to publish the reply is returned so the consumer retries: the check only reads, so a
// redelivery is safe.
func (h *RPC) HandleGeographyCheck(ctx context.Context, payload []byte) error {
	replyTo, _ := ctx.Value(rabbitmq.ContextKeyReplyTo).(string)
	correlationID, _ := ctx.Value(rabbitmq.ContextKeyAMQPCorrelationID).(string)
	if replyTo == "" || correlationID == "" {
		return errMissingReply
	}
	resp := gisResponse{Reason: domain.ReasonInvalidAddress}
	var req gisRequest
	if err := json.Unmarshal(payload, &req); err != nil {
		h.logger.WarnContext(ctx, "geography query is not valid JSON", "error", err)
	} else {
		_, f, err := h.svc.CheckFeasibility(ctx, req.Address)
		if err != nil {
			return fmt.Errorf("check feasibility: %w", err)
		}
		resp = gisResponse{InFootprint: f.Feasible, ZoneID: f.Zone, Technology: f.Technology, Reason: f.Reason}
		h.logger.InfoContext(ctx, "geography checked", "inFootprint", f.Feasible, "reason", f.Reason)
	}
	return h.publisher.PublishToQueue(ctx, replyTo, correlationID, resp)
}

// RoutingKey is the query the handler answers, on ex.domain.market.
const RoutingKey = rabbitmq.QueryGISGeographyCheck

// Bind subscribes the handler to its query.
func (h *RPC) Bind(consumer rabbitmq.Consumer) error {
	if err := consumer.Subscribe(RoutingKey, h.HandleGeographyCheck); err != nil {
		return fmt.Errorf("failed to bind %s: %w", RoutingKey, err)
	}
	return nil
}
