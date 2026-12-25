package handler

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/pkg/rabbitmq"
	"tmf/services/account-payment/internal/core/domain"
)

// ensureStub records what the handler asks the use case for.
type ensureStub struct {
	stub
	created                  bool
	gotCustomer, gotCustName string
	calls                    int
}

func (s *ensureStub) EnsureAccount(_ context.Context, customerID, name string) (bool, error) {
	s.calls++
	s.gotCustomer, s.gotCustName = customerID, name
	return s.created, s.err
}

func TestHandleCustomerCreatedEnsuresTheAccount(t *testing.T) {
	// The payload is customer-management's customer entity (docs/interfaces/account-payment.json):
	// only id and name are read, the rest is ignored.
	payload := `{"id":"cust-1","name":"Ada Lovelace","status":"ACTIVE","partyId":"p-1","partyType":"Individual","contactMediums":[{"type":"email"}]}`
	for _, created := range []bool{true, false} {
		s := &ensureStub{created: created}
		require.NoError(t, NewEventHandler(s).HandleCustomerCreated(context.Background(), []byte(payload)))
		assert.Equal(t, "cust-1", s.gotCustomer)
		assert.Equal(t, "Ada Lovelace", s.gotCustName)
	}
}

func TestHandleCustomerCreatedDeadLettersAMalformedEvent(t *testing.T) {
	for name, payload := range map[string]string{
		"not json":         `{"id":`,
		"not an object":    `[1]`,
		"id is not a text": `{"id":42}`,
		"name is not text": `{"id":"c","name":{}}`,
		"empty payload":    ``,
	} {
		t.Run(name, func(t *testing.T) {
			s := &ensureStub{}
			err := NewEventHandler(s).HandleCustomerCreated(context.Background(), []byte(payload))
			require.Error(t, err)
			assert.True(t, rabbitmq.IsPermanent(err), "must be dead-lettered, not retried: %v", err)
			assert.Zero(t, s.calls, "nothing is created from a malformed event")
		})
	}
}

func TestHandleCustomerCreatedDeadLettersAnEventTheUseCaseRefuses(t *testing.T) {
	// A well-formed event without a usable customer id (missing, blank, too long) is refused by the
	// use case as domain.ErrInvalid and can never succeed.
	s := &ensureStub{}
	s.err = domain.ErrInvalid
	err := NewEventHandler(s).HandleCustomerCreated(context.Background(), []byte(`{"name":"Ada"}`))
	require.Error(t, err)
	assert.True(t, rabbitmq.IsPermanent(err), "%v", err)
}

func TestHandleCustomerCreatedRetriesAStorageFailure(t *testing.T) {
	s := &ensureStub{}
	s.err = errors.New("db down")
	err := NewEventHandler(s).HandleCustomerCreated(context.Background(), []byte(`{"id":"cust-1"}`))
	require.Error(t, err)
	assert.False(t, rabbitmq.IsPermanent(err), "a transient failure is redelivered")
}

// syncStub records what the handler asks the use case for.
type syncStub struct {
	stub
	calls                               int
	gotID, gotName, gotStatus, closedID string
	changed                             bool
}

func (s *syncStub) SyncCustomer(_ context.Context, id, name, status string) (bool, error) {
	s.calls++
	s.gotID, s.gotName, s.gotStatus = id, name, status
	return s.changed, s.err
}

func (s *syncStub) CloseCustomerAccount(_ context.Context, id string) (bool, error) {
	s.calls++
	s.closedID = id
	return s.changed, s.err
}

func TestHandleCustomerChangedSyncsTheAccount(t *testing.T) {
	// customer-management's customer entity: id, name and status are read, the rest is ignored.
	payload := `{"id":"cust-1","name":"Ada King","status":"Suspended","partyId":"p-1","contactMediums":[{"type":"email"}]}`
	for _, changed := range []bool{true, false} {
		s := &syncStub{changed: changed}
		require.NoError(t, NewEventHandler(s).HandleCustomerChanged(context.Background(), []byte(payload)))
		assert.Equal(t, "cust-1", s.gotID)
		assert.Equal(t, "Ada King", s.gotName)
		assert.Equal(t, "Suspended", s.gotStatus)
	}
}

func TestHandleCustomerDeletedClosesTheAccount(t *testing.T) {
	for _, changed := range []bool{true, false} {
		s := &syncStub{changed: changed}
		require.NoError(t, NewEventHandler(s).HandleCustomerDeleted(context.Background(), []byte(`{"id":"cust-1"}`)))
		assert.Equal(t, "cust-1", s.closedID)
	}
}

func TestChangeEventsAreDeadLetteredWhenMalformedOrRefused(t *testing.T) {
	handlers := map[string]func(*EventHandler) func(context.Context, []byte) error{
		"changed": func(h *EventHandler) func(context.Context, []byte) error { return h.HandleCustomerChanged },
		"deleted": func(h *EventHandler) func(context.Context, []byte) error { return h.HandleCustomerDeleted },
	}
	for hname, pick := range handlers {
		for name, payload := range map[string]string{"not json": `{"id":`, "id is not text": `{"id":42}`, "empty": ``} {
			t.Run(hname+"/"+name, func(t *testing.T) {
				s := &syncStub{}
				err := pick(NewEventHandler(s))(context.Background(), []byte(payload))
				require.Error(t, err)
				assert.True(t, rabbitmq.IsPermanent(err), "%v", err)
				assert.Zero(t, s.calls)
			})
		}
		t.Run(hname+"/refused by the use case", func(t *testing.T) {
			s := &syncStub{}
			s.err = domain.ErrInvalid
			err := pick(NewEventHandler(s))(context.Background(), []byte(`{"id":" ","status":"Pending"}`))
			require.Error(t, err)
			assert.True(t, rabbitmq.IsPermanent(err), "%v", err)
		})
		t.Run(hname+"/storage failure is retried", func(t *testing.T) {
			s := &syncStub{}
			s.err = errors.New("db down")
			err := pick(NewEventHandler(s))(context.Background(), []byte(`{"id":"c"}`))
			require.Error(t, err)
			assert.False(t, rabbitmq.IsPermanent(err))
		})
	}
}
