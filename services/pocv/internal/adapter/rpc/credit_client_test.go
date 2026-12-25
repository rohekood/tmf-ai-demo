package rpc

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"tmf/services/pocv/internal/core/domain"
)

type mockExchangeRPC struct {
	reply     string
	err       error
	exchange  string
	key       string
	sentBytes []byte
}

func (m *mockExchangeRPC) RequestToExchange(_ context.Context, exchange, key string, payload any) ([]byte, error) {
	m.exchange, m.key = exchange, key
	m.sentBytes, _ = json.Marshal(payload)
	return []byte(m.reply), m.err
}

func TestCreditClient_Assess(t *testing.T) {
	req := domain.CreditRequest{CustomerID: "c1", MonthlyAmount: 24, Currency: "EUR", CartID: "cart", OrderID: "ord"}
	tests := []struct {
		name     string
		rpc      *mockExchangeRPC
		decision string
		reasons  []string
		errPart  string
	}{
		{"approved", &mockExchangeRPC{reply: `{"decision":"approved","reasons":["TENURE_12M"]}`}, "approved", []string{"TENURE_12M"}, ""},
		{"declined", &mockExchangeRPC{reply: `{"decision":"declined","reasons":["ARREARS_LIMIT_EXCEEDED"]}`}, "declined", []string{"ARREARS_LIMIT_EXCEEDED"}, ""},
		{"referred", &mockExchangeRPC{reply: `{"decision":"referred"}`}, "referred", nil, ""},
		{"transport error", &mockExchangeRPC{err: errors.New("timeout")}, "", nil, "credit check rpc failed"},
		{"error envelope", &mockExchangeRPC{reply: `{"error":"internal error","code":"internal"}`}, "", nil, "no decision"},
		{"unreadable", &mockExchangeRPC{reply: `nope`}, "", nil, "unreadable"},
		{"unknown decision", &mockExchangeRPC{reply: `{"decision":"maybe"}`}, "", nil, "unknown credit decision"},
		{"empty reply", &mockExchangeRPC{reply: `{}`}, "", nil, "unknown credit decision"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := NewCreditClient(tt.rpc).Assess(context.Background(), req)
			if tt.errPart != "" {
				if err == nil || !strings.Contains(err.Error(), tt.errPart) {
					t.Fatalf("err = %v, want %q", err, tt.errPart)
				}
				return
			}
			if err != nil || got.Decision != tt.decision || strings.Join(got.Reasons, ",") != strings.Join(tt.reasons, ",") {
				t.Fatalf("got %+v, %v", got, err)
			}
			if tt.rpc.exchange != "ex.domain.sales" || tt.rpc.key != "cmd.credit.check.assess" {
				t.Errorf("sent to %s %s", tt.rpc.exchange, tt.rpc.key)
			}
			var sent map[string]any
			_ = json.Unmarshal(tt.rpc.sentBytes, &sent)
			if sent["customerId"] != "c1" || sent["monthlyAmount"] != 24.0 || sent["currency"] != "EUR" || sent["cartId"] != "cart" || sent["orderId"] != "ord" || len(sent) != 5 {
				// Exactly these five fields: no credit facts are sent, Credit Check looks the
				// customer's history up itself (gap-025-credit-history-source).
				t.Errorf("request = %s", tt.rpc.sentBytes)
			}
		})
	}
}

func TestCreditClient_Assess_UnsupportedCurrency(t *testing.T) {
	rpc := &mockExchangeRPC{reply: `{"error":"unsupported currency: USD","code":"unsupported_currency"}`}
	_, err := NewCreditClient(rpc).Assess(context.Background(), domain.CreditRequest{CustomerID: "c1", Currency: "USD"})
	if !errors.Is(err, domain.ErrCreditCurrencyUnsupported) {
		t.Fatalf("err = %v, want ErrCreditCurrencyUnsupported", err)
	}
	var sent map[string]any
	_ = json.Unmarshal(rpc.sentBytes, &sent)
	if sent["currency"] != "USD" {
		t.Errorf("request = %s", rpc.sentBytes)
	}
}
