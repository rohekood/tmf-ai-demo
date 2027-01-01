package rpc

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"tmf/services/qualification/internal/core/domain"
	"tmf/services/qualification/internal/core/ports"

	"github.com/google/uuid"
)

type rabbitGISClient struct {
	rpc Requester
}

func NewGISClient(rpc Requester) ports.GISClient {
	return &rabbitGISClient{rpc: rpc}
}

func (c *rabbitGISClient) CheckPolygon(ctx context.Context, address domain.Address) (domain.GISResult, error) {
	reqID := uuid.New().String()
	payload := map[string]any{
		"address":   address,
		"requestId": reqID,
	}

	slog.InfoContext(ctx, "RPC Call: CheckPolygon", "reqID", reqID)

	responseBytes, err := c.rpc.Request(ctx, "query.gis.geography.check", payload)
	if err != nil {
		return domain.GISResult{}, fmt.Errorf("rpc failed: %w", err)
	}

	var resp struct {
		InFootprint bool   `json:"inFootprint"`
		Reason      string `json:"reason"`
	}
	if err := json.Unmarshal(responseBytes, &resp); err != nil {
		return domain.GISResult{}, fmt.Errorf("failed to unmarshal response: %w", err)
	}

	return domain.GISResult{InFootprint: resp.InFootprint, Reason: resp.Reason}, nil
}
