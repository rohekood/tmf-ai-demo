package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"
)

const (
	creditExchange       = "ex.domain.sales" // Credit Check's exchange (q.credit.rpc)
	cmdCreditCheckAssess = "cmd.credit.check.assess"

	// codeUnsupportedCurrency is Credit Check's envelope code for a currency without thresholds.
	codeUnsupportedCurrency = "unsupported_currency"
)

// ExchangeRequestor makes an RPC on a named exchange (rabbitmq.RPCClient.RequestToExchange).
type ExchangeRequestor interface {
	RequestToExchange(ctx context.Context, exchange, routingKey string, payload any) ([]byte, error)
}

type creditClient struct {
	rpc ExchangeRequestor
}

// NewCreditClient returns the Credit Check client over rpc.
func NewCreditClient(rpc ExchangeRequestor) ports.CreditClient {
	return &creditClient{rpc: rpc}
}

// creditCheckRequest is cmd.credit.check.assess; the BFF's checkout pre-check sends the same shape.
type creditCheckRequest struct {
	CustomerID           string  `json:"customerId"`
	MonthlyAmount        float64 `json:"monthlyAmount"`
	Currency             string  `json:"currency"`
	TenureMonths         int     `json:"tenureMonths"`
	DefaultsLast24Months int     `json:"defaultsLast24Months"`
	ArrearsAmount        float64 `json:"arrearsAmount"`
	CartID               string  `json:"cartId"`
	OrderID              string  `json:"orderId"`
}

// creditCheckReply is the decision, or the {"error","code"} envelope when there is none.
type creditCheckReply struct {
	Error    string   `json:"error"`
	Code     string   `json:"code"`
	Decision string   `json:"decision"`
	Reasons  []string `json:"reasons"`
}

// Assess returns Credit Check's decision. Anything that is not exactly one of the three decisions
// is an error, so a caller that fails closed on errors never lets an unscored order through.
func (c *creditClient) Assess(ctx context.Context, req domain.CreditRequest) (domain.CreditAssessment, error) {
	body := creditCheckRequest{
		CustomerID: req.CustomerID, MonthlyAmount: req.MonthlyAmount, Currency: req.Currency,
		CartID: req.CartID, OrderID: req.OrderID,
	}
	resp, err := c.rpc.RequestToExchange(ctx, creditExchange, cmdCreditCheckAssess, body)
	if err != nil {
		return domain.CreditAssessment{}, fmt.Errorf("credit check rpc failed: %w", err)
	}
	var reply creditCheckReply
	if err := json.Unmarshal(resp, &reply); err != nil {
		return domain.CreditAssessment{}, fmt.Errorf("unreadable credit check reply: %w", err)
	}
	if reply.Code == codeUnsupportedCurrency {
		return domain.CreditAssessment{}, fmt.Errorf("%w: %s", domain.ErrCreditCurrencyUnsupported, reply.Error)
	}
	if reply.Error != "" {
		return domain.CreditAssessment{}, errors.New("credit check gave no decision: " + reply.Error)
	}
	switch reply.Decision {
	case domain.CreditApproved, domain.CreditDeclined, domain.CreditReferred:
		return domain.CreditAssessment{Decision: reply.Decision, Reasons: reply.Reasons}, nil
	}
	return domain.CreditAssessment{}, fmt.Errorf("unknown credit decision %q", reply.Decision)
}
