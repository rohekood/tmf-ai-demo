package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"tmf/pkg/rabbitmq"
)

// ErrSessionUnavailable means the qualification session is unknown or expired: the
// qualification service answered NOT_FOUND, or the session is past its expiry.
var ErrSessionUnavailable = errors.New("qualification session unavailable")

// ErrSessionMalformed means the qualification service answered with something that is not a
// usable session (no expiry). It is not ErrSessionUnavailable: the session is not known to
// be expired, the reply is broken.
var ErrSessionMalformed = errors.New("qualification session reply malformed")

// errorCodeNotFound is the `code` the qualification service sends for an unknown or
// expired session.
const errorCodeNotFound = "NOT_FOUND"

// RPCRequester interface for making RPC requests (for testing)
type RPCRequester interface {
	RequestWithHeaders(ctx context.Context, exchange, routingKey string, request any, headers map[string]any) ([]byte, error)
}

// QualificationClient handles RPC calls to the qualification service
type QualificationClient struct {
	rpcClient RPCRequester
}

// NewQualificationClient creates a new qualification RPC client
func NewQualificationClient(rpcClient *rabbitmq.RPCClient) *QualificationClient {
	return &QualificationClient{
		rpcClient: rpcClient,
	}
}

// NewQualificationClientForTest creates a client with a custom RPCRequester (for testing)
func NewQualificationClientForTest(rpcRequester RPCRequester) *QualificationClient {
	return &QualificationClient{
		rpcClient: rpcRequester,
	}
}

// QualificationSession represents a qualification session with pricing
type QualificationSession struct {
	ID                string                       `json:"id"`
	CustomerID        string                       `json:"customerId"`
	QualifiedOffering []QualifiedOfferingWithPrice `json:"qualifiedOffers"`
	ExpiresAt         time.Time                    `json:"expiresAt"`
	Status            string                       `json:"status"`
}

// QualifiedOfferingWithPrice represents an offering with its calculated price
type QualifiedOfferingWithPrice struct {
	OfferingID string    `json:"offeringId"`
	PriceInfo  PriceInfo `json:"price"`
	Eligible   string    `json:"eligibility"` // Changed to string to match "QUALIFIED"
}

type PriceInfo struct {
	Amount   float64 `json:"amount"`
	Currency string  `json:"currency"`
}

// GetSession retrieves a qualification session by ID
func (c *QualificationClient) GetSession(ctx context.Context, sessionID string) (*QualificationSession, error) {
	request := map[string]string{
		"sessionId": sessionID,
	}

	// Call RPC: query.qual.session.get
	respBytes, err := c.rpcClient.RequestWithHeaders(
		ctx,
		"ex.domain.market",
		"query.qual.session.get",
		request,
		nil,
	)
	if err != nil {
		return nil, fmt.Errorf("failed to get qualification session: %w", err)
	}

	// The service answers a failed query with an {"error","code"} envelope instead of a
	// session; read it rather than inferring the failure from a zero ExpiresAt.
	var envelope struct {
		Error *string `json:"error"`
		Code  string  `json:"code"`
	}
	if json.Unmarshal(respBytes, &envelope) == nil && envelope.Error != nil {
		if envelope.Code == errorCodeNotFound {
			return nil, fmt.Errorf("%w: %s", ErrSessionUnavailable, *envelope.Error)
		}
		return nil, fmt.Errorf("failed to get qualification session: %s", *envelope.Error)
	}

	var session QualificationSession
	if err := json.Unmarshal(respBytes, &session); err != nil {
		return nil, fmt.Errorf("failed to unmarshal session response: %w", err)
	}

	// A reply with no expiry is not a session the service meant to send (for instance an
	// unrelated payload that decoded without error); do not report it as expired.
	if session.ExpiresAt.IsZero() {
		return nil, fmt.Errorf("%w: missing expiresAt", ErrSessionMalformed)
	}

	// Validate session is not expired
	if time.Now().UTC().After(session.ExpiresAt) {
		return nil, fmt.Errorf("%w: qualification session has expired", ErrSessionUnavailable)
	}

	return &session, nil
}

// GetOfferingPrice implements the interface method for extracting offering price
func (s *QualificationSession) GetOfferingPrice(offeringID string) (price float64, currency string, eligible bool, found bool) {
	for _, offering := range s.QualifiedOffering {
		if offering.OfferingID == offeringID {
			isEligible := offering.Eligible == "QUALIFIED" || offering.Eligible == "true"
			return offering.PriceInfo.Amount, offering.PriceInfo.Currency, isEligible, true
		}
	}
	return 0, "", false, false
}

// GetPriceForOfferingWrapper is a wrapper method that returns an interface type
func (c *QualificationClient) GetPriceForOfferingWrapper(sessionInterface any, offeringID string) (any, error) {
	price, currency, err := c.GetPriceForOffering(sessionInterface, offeringID)
	if err != nil {
		return nil, err
	}
	return map[string]any{
		"price":    price,
		"currency": currency,
	}, nil
}

// GetPriceForOffering extracts the price for a specific offering from the session
// Deprecated: Use GetOfferingPrice on the session directly
func (c *QualificationClient) GetPriceForOffering(sessionInterface any, offeringID string) (float64, string, error) {
	session, ok := sessionInterface.(*QualificationSession)
	if !ok {
		return 0, "", fmt.Errorf("invalid session type")
	}

	for _, offering := range session.QualifiedOffering {
		if offering.OfferingID == offeringID {
			if offering.Eligible != "QUALIFIED" && offering.Eligible != "true" {
				return 0, "", fmt.Errorf("offering %s is not eligible in this session", offeringID)
			}
			return offering.PriceInfo.Amount, offering.PriceInfo.Currency, nil
		}
	}
	return 0, "", fmt.Errorf("offering %s not found in qualification session", offeringID)
}
