package usecase

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"
	"tmf/pkg/rabbitmq"

	"tmf/services/pocv/internal/core/domain"
	"tmf/services/pocv/internal/core/ports"
)

type mockSagaRepository struct {
	getByCartID func(ctx context.Context, cartID string) (*domain.SagaInstance, error)
	completed   func(ctx context.Context, cartID string) (*domain.SagaInstance, error)
	createAlias func(ctx context.Context, aliasID, sagaID string) error
	getByAlias  func(ctx context.Context, aliasID string) (*domain.SagaInstance, error)
	create      func(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error
	get         func(ctx context.Context, id string) (*domain.SagaInstance, error)
	update      func(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error
	inTx        func(ctx context.Context, fn func(ctx context.Context) error) error
	listHeld    func(ctx context.Context, afterID string, limit int) ([]*domain.SagaInstance, error)
	listStale   func(ctx context.Context, statuses []domain.SagaStatus, cutoff time.Time, limit int) ([]string, error)
	locked      int // GetForUpdate calls
	inTxDepth   int
	lockedOutTx int // GetForUpdate calls made outside Run
}

// GetForUpdate reads through get, like Get, and records whether a transaction was open.
func (m *mockSagaRepository) GetForUpdate(ctx context.Context, id string) (*domain.SagaInstance, error) {
	m.locked++
	if m.inTxDepth == 0 {
		m.lockedOutTx++
	}
	return m.Get(ctx, id)
}

// Run makes the mock repository double as the TransactionManager.
func (m *mockSagaRepository) Run(ctx context.Context, fn func(ctx context.Context) error) error {
	m.inTxDepth++
	defer func() { m.inTxDepth-- }()
	if m.inTx != nil {
		return m.inTx(ctx, fn)
	}
	return fn(ctx)
}

func (m *mockSagaRepository) ListStalePendingIDs(ctx context.Context, statuses []domain.SagaStatus, cutoff time.Time, limit int) ([]string, error) {
	if m.listStale != nil {
		return m.listStale(ctx, statuses, cutoff, limit)
	}
	return nil, nil
}

func (m *mockSagaRepository) ListHeld(ctx context.Context, afterID string, limit int) ([]*domain.SagaInstance, error) {
	if m.listHeld != nil {
		return m.listHeld(ctx, afterID, limit)
	}
	return nil, nil
}

func (m *mockSagaRepository) CreateAlias(ctx context.Context, aliasID, sagaID string) error {
	if m.createAlias != nil {
		return m.createAlias(ctx, aliasID, sagaID)
	}
	return nil
}

func (m *mockSagaRepository) GetByAlias(ctx context.Context, aliasID string) (*domain.SagaInstance, error) {
	if m.getByAlias != nil {
		return m.getByAlias(ctx, aliasID)
	}
	return nil, nil
}

func (m *mockSagaRepository) GetCompletedByCartID(ctx context.Context, cartID string) (*domain.SagaInstance, error) {
	if m.completed != nil {
		return m.completed(ctx, cartID)
	}
	return nil, nil
}

func (m *mockSagaRepository) GetActiveByCartID(ctx context.Context, cartID string) (*domain.SagaInstance, error) {
	if m.getByCartID != nil {
		return m.getByCartID(ctx, cartID)
	}
	return nil, nil
}

func (m *mockSagaRepository) Create(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	if m.create != nil {
		return m.create(ctx, saga, events)
	}
	return nil
}

func (m *mockSagaRepository) Get(ctx context.Context, id string) (*domain.SagaInstance, error) {
	if m.get != nil {
		return m.get(ctx, id)
	}
	return nil, nil
}

func (m *mockSagaRepository) Update(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
	if m.update != nil {
		return m.update(ctx, saga, events)
	}
	return nil
}

type mockCartClient struct {
	getCart func(ctx context.Context, id string) (map[string]any, error)
}

func (m *mockCartClient) GetCart(ctx context.Context, id string) (map[string]any, error) {
	if m.getCart != nil {
		return m.getCart(ctx, id)
	}
	return nil, nil
}

func TestStartSaga(t *testing.T) {
	ctx := context.Background()
	cartID := "cart-123"

	tests := []struct {
		name        string
		repo        *mockSagaRepository
		cartClient  *mockCartClient
		expectError bool
	}{
		{
			name: "Success",
			repo: &mockSagaRepository{
				getByCartID: func(ctx context.Context, cartID string) (*domain.SagaInstance, error) {
					return nil, nil
				},
				create: func(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
					return nil
				},
			},
			cartClient: &mockCartClient{
				getCart: func(ctx context.Context, id string) (map[string]any, error) {
					return map[string]any{
						"items": []any{"item1", "item2"},
					}, nil
				},
			},
			expectError: false,
		},
		{
			name: "Existing Saga",
			repo: &mockSagaRepository{
				getByCartID: func(ctx context.Context, cartID string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{ID: "existing-id"}, nil
				},
			},
			cartClient:  &mockCartClient{},
			expectError: false,
		},
		{
			name: "GetActiveByCartID Error",
			repo: &mockSagaRepository{
				getByCartID: func(ctx context.Context, cartID string) (*domain.SagaInstance, error) {
					return nil, errors.New("db error")
				},
			},
			cartClient:  &mockCartClient{},
			expectError: true,
		},
		{
			name: "GetCart Error",
			repo: &mockSagaRepository{
				getByCartID: func(ctx context.Context, cartID string) (*domain.SagaInstance, error) {
					return nil, nil
				},
			},
			cartClient: &mockCartClient{
				getCart: func(ctx context.Context, id string) (map[string]any, error) {
					return nil, errors.New("client error")
				},
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := NewSagaUseCase(tt.repo, tt.repo, tt.cartClient)
			err := uc.StartSaga(ctx, cartID, "", testPaymentToken)
			if (err != nil) != tt.expectError {
				t.Errorf("StartSaga() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandleInventoryReserved(t *testing.T) {
	ctx := context.Background()
	sagaID := "saga-123"

	tests := []struct {
		name        string
		repo        *mockSagaRepository
		expectError bool
	}{
		{
			name: "Success",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					payload, _ := json.Marshal(map[string]any{"totalPriceAmount": float64(100)})
					return &domain.SagaInstance{
						ID:          sagaID,
						Status:      domain.SagaStatusInProgress,
						CurrentStep: domain.StepInventory,
						Payload:     payload,
					}, nil
				},
				update: func(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
					if saga.CurrentStep != domain.StepPayment {
						return errors.New("wrong step")
					}
					if len(events) != 2 {
						return errors.New("missing event")
					}
					return nil
				},
			},
			expectError: false,
		},
		{
			name: "Get Error",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return nil, errors.New("db error")
				},
			},
			expectError: true,
		},
		{
			name: "Wrong Step (Idempotency)",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{
						ID:          sagaID,
						CurrentStep: domain.StepPayment,
					}, nil
				},
			},
			expectError: false, // returns nil
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := NewSagaUseCase(tt.repo, tt.repo, nil)
			err := uc.HandleInventoryReserved(ctx, sagaID)
			if (err != nil) != tt.expectError {
				t.Errorf("HandleInventoryReserved() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandleInventoryFailed(t *testing.T) {
	ctx := context.Background()
	sagaID := "saga-123"

	tests := []struct {
		name        string
		repo        *mockSagaRepository
		expectError bool
	}{
		{
			name: "Success",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{ID: sagaID, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory}, nil
				},
				update: func(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
					return nil
				},
			},
			expectError: false,
		},
		{
			name: "Get Error",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return nil, errors.New("db error")
				},
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := NewSagaUseCase(tt.repo, tt.repo, nil)
			err := uc.HandleInventoryFailed(ctx, sagaID)
			if (err != nil) != tt.expectError {
				t.Errorf("HandleInventoryFailed() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandlePaymentAuthorized(t *testing.T) {
	ctx := context.Background()
	sagaID := "saga-123"

	tests := []struct {
		name        string
		repo        *mockSagaRepository
		expectError bool
	}{
		{
			name: "Success",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{
						ID:          sagaID,
						Status:      domain.SagaStatusInProgress,
						CurrentStep: domain.StepPayment,
						Payload:     []byte(`{}`),
					}, nil
				},
				update: func(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
					return nil
				},
			},
			expectError: false,
		},
		{
			name: "Wrong Step",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{
						ID:          sagaID,
						CurrentStep: domain.StepInventory,
					}, nil
				},
			},
			expectError: false,
		},
		{
			name: "Get Error",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return nil, errors.New("db error")
				},
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := NewSagaUseCase(tt.repo, tt.repo, nil)
			err := uc.HandlePaymentAuthorized(ctx, sagaID)
			if (err != nil) != tt.expectError {
				t.Errorf("HandlePaymentAuthorized() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandlePaymentDeclined(t *testing.T) {
	ctx := context.Background()
	sagaID := "saga-123"

	tests := []struct {
		name        string
		repo        *mockSagaRepository
		expectError bool
	}{
		{
			name: "Success",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{ID: sagaID, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepPayment}, nil
				},
				update: func(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
					return nil
				},
			},
			expectError: false,
		},
		{
			name: "Get Error",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return nil, errors.New("db error")
				},
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := NewSagaUseCase(tt.repo, tt.repo, nil)
			err := uc.HandlePaymentDeclined(ctx, sagaID, "")
			if (err != nil) != tt.expectError {
				t.Errorf("HandlePaymentDeclined() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestHandleInventoryReleased(t *testing.T) {
	ctx := context.Background()
	sagaID := "saga-123"

	tests := []struct {
		name        string
		saga        *domain.SagaInstance
		getErr      error
		updateErr   error
		wantUpdate  bool
		wantStatus  domain.SagaStatus
		expectError bool
	}{
		{name: "Compensating saga ends FAILED", saga: &domain.SagaInstance{ID: sagaID, Status: domain.SagaStatusCompensating},
			wantUpdate: true, wantStatus: domain.SagaStatusFailed},
		{name: "Already FAILED is a no-op (redelivery)", saga: &domain.SagaInstance{ID: sagaID, Status: domain.SagaStatusFailed}},
		{name: "In-progress saga is left alone", saga: &domain.SagaInstance{ID: sagaID, Status: domain.SagaStatusInProgress}},
		{name: "Unknown saga is ignored"},
		{name: "Get Error", getErr: errors.New("db error"), expectError: true},
		{name: "Update Error", saga: &domain.SagaInstance{ID: sagaID, Status: domain.SagaStatusCompensating},
			updateErr: errors.New("db error"), wantUpdate: true, wantStatus: domain.SagaStatusFailed, expectError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var updated *domain.SagaInstance
			var events []domain.OutboxEvent
			repo := &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) { return tt.saga, tt.getErr },
				update: func(ctx context.Context, saga *domain.SagaInstance, ev []domain.OutboxEvent) error {
					updated, events = saga, ev
					return tt.updateErr
				},
			}
			err := NewSagaUseCase(repo, repo, nil).HandleInventoryReleased(ctx, sagaID)
			if (err != nil) != tt.expectError {
				t.Errorf("HandleInventoryReleased() error = %v, expectError %v", err, tt.expectError)
			}
			if (updated != nil) != tt.wantUpdate {
				t.Fatalf("update called = %v, want %v", updated != nil, tt.wantUpdate)
			}
			if tt.wantUpdate && (updated.Status != tt.wantStatus || len(events) != 1 || events[0].Topic != rabbitmq.EvtOrderSagaStatusChanged) {
				t.Errorf("status = %s events = %d, want %s and one status event", updated.Status, len(events), tt.wantStatus)
			}
		})
	}
}

func TestHandleOrderCreated(t *testing.T) {
	ctx := context.Background()
	sagaID := "saga-123"

	tests := []struct {
		name        string
		repo        *mockSagaRepository
		expectError bool
	}{
		{
			name: "Success",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{ID: sagaID, Status: domain.SagaStatusInProgress, CurrentStep: domain.StepOrderCreation}, nil
				},
				update: func(ctx context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
					return nil
				},
			},
			expectError: false,
		},
		{
			name: "Get Error",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return nil, errors.New("db error")
				},
			},
			expectError: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := NewSagaUseCase(tt.repo, tt.repo, nil)
			err := uc.HandleOrderCreated(ctx, sagaID, "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22")
			if (err != nil) != tt.expectError {
				t.Errorf("HandleOrderCreated() error = %v, expectError %v", err, tt.expectError)
			}
		})
	}
}

func TestGetSaga(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name        string
		id          string
		repo        *mockSagaRepository
		expectError bool
		expectNil   bool
	}{
		{
			name: "Success",
			id:   "s1",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{ID: id}, nil
				},
			},
			expectError: false,
			expectNil:   false,
		},
		{
			name: "NotFound",
			id:   "s2",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return nil, nil
				},
			},
			expectError: false,
			expectNil:   true,
		},
		{
			name: "Error",
			id:   "s3",
			repo: &mockSagaRepository{
				get: func(ctx context.Context, id string) (*domain.SagaInstance, error) {
					return nil, errors.New("db error")
				},
			},
			expectError: true,
			expectNil:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uc := NewSagaUseCase(tt.repo, tt.repo, nil)
			res, err := uc.GetSaga(ctx, tt.id)
			if (err != nil) != tt.expectError {
				t.Errorf("GetSaga() error = %v, expectError %v", err, tt.expectError)
			}
			if tt.expectNil && res != nil {
				t.Errorf("GetSaga() expected nil result, got %v", res)
			}
			if !tt.expectNil && res == nil {
				t.Errorf("GetSaga() expected non-nil result")
			}
		})
	}
}

func TestStartSaga_SagaID(t *testing.T) {
	ctx := context.Background()
	run := func(sagaID string) (*domain.SagaInstance, []domain.OutboxEvent) {
		var got *domain.SagaInstance
		var evts []domain.OutboxEvent
		repo := &mockSagaRepository{create: func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
			got, evts = s, e
			return nil
		}}
		cc := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) {
			return map[string]any{"items": []any{}}, nil
		}}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", sagaID, testPaymentToken); err != nil {
			t.Fatalf("StartSaga: %v", err)
		}
		return got, evts
	}

	t.Run("adopts caller-supplied id", func(t *testing.T) {
		saga, evts := run("bff-saga-id")
		if saga.ID != "bff-saga-id" {
			t.Errorf("saga ID = %q, want bff-saga-id", saga.ID)
		}
		var cmd map[string]any
		_ = json.Unmarshal(evts[0].Payload, &cmd)
		if cmd["sagaId"] != "bff-saga-id" {
			t.Errorf("outbox command sagaId = %v, want bff-saga-id", cmd["sagaId"])
		}
	})

	t.Run("generates id when none supplied", func(t *testing.T) {
		saga, _ := run("")
		if saga.ID == "" {
			t.Error("expected a generated saga ID")
		}
	})
}

func TestStartSaga_RepeatCheckout(t *testing.T) {
	ctx := context.Background()
	existing := &domain.SagaInstance{ID: "existing-id", CartID: "cart-1", Status: domain.SagaStatusInProgress}
	cc := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) {
		return map[string]any{"items": []any{}}, nil
	}}

	t.Run("active saga: incoming id becomes an alias, no new saga", func(t *testing.T) {
		var aliasID, aliasTo string
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) { return existing, nil },
			createAlias: func(_ context.Context, a, s string) error { aliasID, aliasTo = a, s; return nil },
			create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
				t.Error("must not create a saga")
				return nil
			},
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "new-id", testPaymentToken); err != nil {
			t.Fatalf("StartSaga: %v", err)
		}
		if aliasID != "new-id" || aliasTo != "existing-id" {
			t.Errorf("alias = %q -> %q, want new-id -> existing-id", aliasID, aliasTo)
		}
	})

	t.Run("active saga: no incoming id or the same id records no alias", func(t *testing.T) {
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) { return existing, nil },
			createAlias: func(context.Context, string, string) error { t.Error("must not alias"); return nil },
		}
		uc := NewSagaUseCase(repo, repo, cc)
		for _, id := range []string{"", "existing-id"} {
			if err := uc.StartSaga(ctx, "cart-1", id, testPaymentToken); err != nil {
				t.Errorf("StartSaga(%q): %v", id, err)
			}
		}
	})

	t.Run("alias error is returned", func(t *testing.T) {
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) { return existing, nil },
			createAlias: func(context.Context, string, string) error { return errors.New("db") },
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "new-id", testPaymentToken); err == nil {
			t.Error("expected error")
		}
	})

	t.Run("redelivered command for an existing saga is a no-op", func(t *testing.T) {
		repo := &mockSagaRepository{
			get: func(context.Context, string) (*domain.SagaInstance, error) { return existing, nil },
			create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
				t.Error("must not create")
				return nil
			},
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "existing-id", testPaymentToken); err != nil {
			t.Errorf("StartSaga: %v", err)
		}
	})

	t.Run("lookup of the incoming id fails", func(t *testing.T) {
		repo := &mockSagaRepository{get: func(context.Context, string) (*domain.SagaInstance, error) { return nil, errors.New("db") }}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "new-id", testPaymentToken); err == nil {
			t.Error("expected error")
		}
	})

	t.Run("create loses the race to a concurrent checkout: aliased", func(t *testing.T) {
		calls := 0
		var aliasTo string
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) {
				calls++
				if calls == 1 {
					return nil, nil
				}
				return existing, nil
			},
			create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
				return fmt.Errorf("insert: %w", domain.ErrActiveSagaExists)
			},
			createAlias: func(_ context.Context, _, s string) error { aliasTo = s; return nil },
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "new-id", testPaymentToken); err != nil {
			t.Fatalf("StartSaga: %v", err)
		}
		if aliasTo != "existing-id" {
			t.Errorf("aliased to %q, want existing-id", aliasTo)
		}
	})

	t.Run("create fails for another reason while a saga is active: error returned, not aliased", func(t *testing.T) {
		calls := 0
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) {
				calls++
				if calls == 1 {
					return nil, nil
				}
				return existing, nil
			},
			create:      func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return errors.New("db down") },
			createAlias: func(context.Context, string, string) error { t.Error("must not alias"); return nil },
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "new-id", testPaymentToken); err == nil {
			t.Error("expected error")
		}
	})

	t.Run("create loses the race but the winner is gone again: error returned", func(t *testing.T) {
		repo := &mockSagaRepository{
			create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
				return domain.ErrActiveSagaExists
			},
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "new-id", testPaymentToken); !errors.Is(err, domain.ErrActiveSagaExists) {
			t.Errorf("err = %v, want ErrActiveSagaExists", err)
		}
	})

	t.Run("redelivered command whose id is an alias is a no-op", func(t *testing.T) {
		repo := &mockSagaRepository{
			getByAlias: func(_ context.Context, a string) (*domain.SagaInstance, error) {
				if a == "alias-id" {
					return existing, nil
				}
				return nil, nil
			},
			create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
				t.Error("must not create")
				return nil
			},
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "alias-id", testPaymentToken); err != nil {
			t.Errorf("StartSaga: %v", err)
		}
	})

	t.Run("create fails for another reason: error returned", func(t *testing.T) {
		repo := &mockSagaRepository{
			create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return errors.New("db down") },
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "new-id", testPaymentToken); err == nil {
			t.Error("expected error")
		}
	})

	t.Run("terminal saga does not hold the cart (repo returns only active)", func(t *testing.T) {
		var created *domain.SagaInstance
		repo := &mockSagaRepository{
			create: func(_ context.Context, s *domain.SagaInstance, _ []domain.OutboxEvent) error { created = s; return nil },
		}
		if err := NewSagaUseCase(repo, repo, cc).StartSaga(ctx, "cart-1", "new-id", testPaymentToken); err != nil {
			t.Fatalf("StartSaga: %v", err)
		}
		if created == nil || created.ID != "new-id" {
			t.Errorf("expected a new saga new-id, got %v", created)
		}
	})
}

func TestGetSaga_ResolvesAlias(t *testing.T) {
	ctx := context.Background()
	target := &domain.SagaInstance{ID: "real"}
	repo := &mockSagaRepository{getByAlias: func(_ context.Context, a string) (*domain.SagaInstance, error) {
		if a == "alias" {
			return target, nil
		}
		return nil, nil
	}}
	uc := NewSagaUseCase(repo, repo, nil)
	if got, err := uc.GetSaga(ctx, "alias"); err != nil || got != target {
		t.Errorf("GetSaga(alias) = %v, %v", got, err)
	}
	if got, err := uc.GetSaga(ctx, "none"); err != nil || got != nil {
		t.Errorf("GetSaga(none) = %v, %v", got, err)
	}
}

// TestDeclinedPaymentSagaEndsFailedAfterRelease walks the whole compensation:
// a declined payment parks the saga in COMPENSATING and queues the release
// command; only the provider's release confirmation moves it to FAILED.
func TestDeclinedPaymentSagaEndsFailedAfterRelease(t *testing.T) {
	ctx := context.Background()
	stored := &domain.SagaInstance{ID: "saga-1", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepPayment}
	var queued []domain.OutboxEvent
	repo := &mockSagaRepository{
		get: func(ctx context.Context, id string) (*domain.SagaInstance, error) { return stored, nil },
		update: func(ctx context.Context, saga *domain.SagaInstance, ev []domain.OutboxEvent) error {
			stored = saga
			queued = append(queued, ev...)
			return nil
		},
	}
	uc := NewSagaUseCase(repo, repo, nil)

	if err := uc.HandlePaymentDeclined(ctx, "saga-1", ""); err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.SagaStatusCompensating {
		t.Fatalf("after decline status = %s, want COMPENSATING", stored.Status)
	}
	if len(queued) != 2 || queued[0].Topic != rabbitmq.CmdInventoryResourceRelease || queued[1].Topic != rabbitmq.EvtOrderSagaStatusChanged {
		t.Fatalf("queued = %+v, want the release command and a status event", queued)
	}

	if err := uc.HandleInventoryReleased(ctx, "saga-1"); err != nil {
		t.Fatal(err)
	}
	if stored.Status != domain.SagaStatusFailed {
		t.Fatalf("after release status = %s, want FAILED", stored.Status)
	}
}

// Every saga step handler reads the saga with a row lock inside a transaction, so
// a concurrent redelivery cannot race it.
func TestSagaHandlers_LockSagaInsideTransaction(t *testing.T) {
	ctx := context.Background()
	handlers := map[string]func(*sagaUseCase) error{
		"InventoryReserved": func(u *sagaUseCase) error { return u.HandleInventoryReserved(ctx, "s") },
		"InventoryFailed":   func(u *sagaUseCase) error { return u.HandleInventoryFailed(ctx, "s") },
		"PaymentAuthorized": func(u *sagaUseCase) error { return u.HandlePaymentAuthorized(ctx, "s") },
		"PaymentDeclined":   func(u *sagaUseCase) error { return u.HandlePaymentDeclined(ctx, "s", "") },
		"InventoryReleased": func(u *sagaUseCase) error { return u.HandleInventoryReleased(ctx, "s") },
		"OrderCreated":      func(u *sagaUseCase) error { return u.HandleOrderCreated(ctx, "s", "o") },
	}
	for name, call := range handlers {
		t.Run(name, func(t *testing.T) {
			repo := &mockSagaRepository{get: func(context.Context, string) (*domain.SagaInstance, error) {
				return &domain.SagaInstance{ID: "s", Status: domain.SagaStatusInProgress}, nil
			}}
			if err := call(NewSagaUseCase(repo, repo, nil).(*sagaUseCase)); err != nil {
				t.Fatal(err)
			}
			if repo.locked != 1 || repo.lockedOutTx != 0 {
				t.Errorf("GetForUpdate calls = %d (outside a transaction: %d), want 1 inside InTx", repo.locked, repo.lockedOutTx)
			}
		})
	}

	t.Run("transaction error is returned", func(t *testing.T) {
		repo := &mockSagaRepository{inTx: func(context.Context, func(context.Context) error) error { return errors.New("begin failed") }}
		if err := NewSagaUseCase(repo, repo, nil).HandleOrderCreated(ctx, "s", "o"); err == nil {
			t.Error("expected the transaction error")
		}
	})
}

// The order id the Order Management reply reports is stored on the saga when it
// completes, so the saga query can return it.
func TestHandleOrderCreated_RecordsOrderID(t *testing.T) {
	const orderID = "0c1d2e3f-6a53-4c8e-9f55-0e0b3a8e7a22"
	var stored *domain.SagaInstance
	repo := &mockSagaRepository{
		get: func(context.Context, string) (*domain.SagaInstance, error) {
			return &domain.SagaInstance{ID: "s", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepOrderCreation}, nil
		},
		update: func(_ context.Context, saga *domain.SagaInstance, _ []domain.OutboxEvent) error {
			stored = saga
			return nil
		},
	}
	if err := NewSagaUseCase(repo, repo, nil).HandleOrderCreated(context.Background(), "s", orderID); err != nil {
		t.Fatal(err)
	}
	if stored == nil || stored.Status != domain.SagaStatusCompleted {
		t.Fatalf("saga = %+v, want COMPLETED", stored)
	}
	if stored.OrderID == nil || *stored.OrderID != orderID {
		t.Errorf("OrderID = %v, want %s", stored.OrderID, orderID)
	}
}

// The order command carries the saga id so Order Management can echo it in
// evt.order.management.created and POCV can match the reply to the saga.
func TestHandlePaymentAuthorized_OrderCommandCarriesSagaID(t *testing.T) {
	for name, payload := range map[string][]byte{
		"cart payload": []byte(`{"cartId":"c1","items":[]}`),
		"null payload": []byte(`null`),
	} {
		t.Run(name, func(t *testing.T) {
			var events []domain.OutboxEvent
			repo := &mockSagaRepository{
				get: func(context.Context, string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{ID: "saga-9", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepPayment, Payload: payload}, nil
				},
				update: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error {
					events = e
					return nil
				},
			}
			if err := NewSagaUseCase(repo, repo, nil).HandlePaymentAuthorized(context.Background(), "saga-9"); err != nil {
				t.Fatal(err)
			}
			if len(events) != 2 || events[1].Topic != rabbitmq.EvtOrderSagaStatusChanged {
				t.Fatalf("events = %d, want the order command and a status event", len(events))
			}
			var cmd map[string]any
			if err := json.Unmarshal(events[0].Payload, &cmd); err != nil {
				t.Fatal(err)
			}
			if cmd["sagaId"] != "saga-9" {
				t.Errorf("order command sagaId = %v, want saga-9 (payload %s)", cmd["sagaId"], events[0].Payload)
			}
			if name == "cart payload" && cmd["cartId"] != "c1" {
				t.Errorf("cart fields must be kept, got %s", events[0].Payload)
			}
		})
	}
}

// userHeader decodes the X-User-ID an outbox event is stored with ("" if none).
func userHeader(t *testing.T, e domain.OutboxEvent) string {
	t.Helper()
	if len(e.Headers) == 0 {
		return ""
	}
	var h map[string]string
	if err := json.Unmarshal(e.Headers, &h); err != nil {
		t.Fatalf("headers %q: %v", e.Headers, err)
	}
	return h[rabbitmq.HeaderUserID]
}

// A saga started on behalf of a user stores that user and stamps X-User-ID on
// the command and on the status event it writes to the outbox.
func TestStartSaga_StampsOriginatingUser(t *testing.T) {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|alice")
	var saga *domain.SagaInstance
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{create: func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
		saga, events = s, e
		return nil
	}}
	cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil }}
	if err := NewSagaUseCase(repo, repo, cart).StartSaga(ctx, "cart-1", "saga-1", testPaymentToken); err != nil {
		t.Fatal(err)
	}
	if saga.UserID != "auth0|alice" {
		t.Errorf("saga user = %q, want auth0|alice", saga.UserID)
	}
	if len(events) != 2 || events[0].Topic != rabbitmq.CmdInventoryResourceReserve || events[1].Topic != rabbitmq.EvtOrderSagaStatusChanged {
		t.Fatalf("events = %+v, want reserve command and status event", events)
	}
	for _, e := range events {
		if got := userHeader(t, e); got != "auth0|alice" {
			t.Errorf("%s X-User-ID = %q, want auth0|alice", e.Topic, got)
		}
	}
	var st map[string]any
	if err := json.Unmarshal(events[1].Payload, &st); err != nil {
		t.Fatal(err)
	}
	if st["sagaId"] != "saga-1" || st["status"] != "IN_PROGRESS" || st["currentStep"] != "INVENTORY" {
		t.Errorf("status payload = %s", events[1].Payload)
	}
}

// Without a user (a command that carried none) nothing is stamped.
func TestStartSaga_NoUserNoHeaders(t *testing.T) {
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{create: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error {
		events = e
		return nil
	}}
	cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil }}
	if err := NewSagaUseCase(repo, repo, cart).StartSaga(context.Background(), "cart-1", "", testPaymentToken); err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if len(e.Headers) != 0 {
			t.Errorf("%s headers = %s, want none", e.Topic, e.Headers)
		}
	}
}

// A reply-triggered step has no user in its context (providers do not echo
// one); the events it writes carry the user stored on the saga.
func TestReplySteps_StampSagaUser(t *testing.T) {
	steps := map[string]struct {
		saga *domain.SagaInstance
		run  func(ports.SagaUseCase) error
		want []string // topics
		stat string
	}{
		"inventory reserved": {&domain.SagaInstance{ID: "s", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepInventory, Payload: []byte(`{"totalPriceAmount":10}`), PaymentMethodToken: testPaymentToken},
			func(u ports.SagaUseCase) error { return u.HandleInventoryReserved(context.Background(), "s") },
			[]string{rabbitmq.CmdPaymentTransactionAuthorize, rabbitmq.EvtOrderSagaStatusChanged}, "IN_PROGRESS"},
		"payment authorized": {&domain.SagaInstance{ID: "s", Status: domain.SagaStatusInProgress, CurrentStep: domain.StepPayment, Payload: []byte(`{}`)},
			func(u ports.SagaUseCase) error { return u.HandlePaymentAuthorized(context.Background(), "s") },
			[]string{rabbitmq.CmdOrderManagementCreate, rabbitmq.EvtOrderSagaStatusChanged}, "IN_PROGRESS"},
		"payment declined": {&domain.SagaInstance{ID: "s", CurrentStep: domain.StepPayment, Payload: []byte(`{}`)},
			func(u ports.SagaUseCase) error { return u.HandlePaymentDeclined(context.Background(), "s", "") },
			[]string{rabbitmq.CmdInventoryResourceRelease, rabbitmq.EvtOrderSagaStatusChanged}, "COMPENSATING"},
		"inventory failed": {&domain.SagaInstance{ID: "s", CurrentStep: domain.StepInventory},
			func(u ports.SagaUseCase) error { return u.HandleInventoryFailed(context.Background(), "s") },
			[]string{rabbitmq.EvtOrderSagaStatusChanged}, "FAILED"},
		"inventory released": {&domain.SagaInstance{ID: "s", Status: domain.SagaStatusCompensating},
			func(u ports.SagaUseCase) error { return u.HandleInventoryReleased(context.Background(), "s") },
			[]string{rabbitmq.EvtOrderSagaStatusChanged}, "FAILED"},
		"order created": {&domain.SagaInstance{ID: "s", CurrentStep: domain.StepOrderCreation},
			func(u ports.SagaUseCase) error { return u.HandleOrderCreated(context.Background(), "s", "order-7") },
			[]string{rabbitmq.EvtOrderSagaStatusChanged}, "COMPLETED"},
	}
	for name, tc := range steps {
		t.Run(name, func(t *testing.T) {
			tc.saga.UserID = "auth0|bob"
			var events []domain.OutboxEvent
			repo := &mockSagaRepository{
				get:    func(context.Context, string) (*domain.SagaInstance, error) { return tc.saga, nil },
				update: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error { events = e; return nil },
			}
			if tc.saga.Status == "" {
				tc.saga.Status = domain.SagaStatusInProgress
				if name == "inventory released" {
					tc.saga.Status = domain.SagaStatusCompensating
				}
			}
			if err := tc.run(NewSagaUseCase(repo, repo, nil)); err != nil {
				t.Fatal(err)
			}
			if len(events) != len(tc.want) {
				t.Fatalf("events = %+v, want topics %v", events, tc.want)
			}
			for i, e := range events {
				if e.Topic != tc.want[i] {
					t.Errorf("event %d topic = %s, want %s", i, e.Topic, tc.want[i])
				}
				if got := userHeader(t, e); got != "auth0|bob" {
					t.Errorf("%s X-User-ID = %q, want the saga's auth0|bob", e.Topic, got)
				}
			}
			last := events[len(events)-1]
			var st map[string]any
			if err := json.Unmarshal(last.Payload, &st); err != nil {
				t.Fatal(err)
			}
			if st["sagaId"] != "s" || st["status"] != tc.stat {
				t.Errorf("status payload = %s, want status %s", last.Payload, tc.stat)
			}
			if name == "order created" && st["orderId"] != "order-7" {
				t.Errorf("status payload = %s, want orderId order-7", last.Payload)
			}
		})
	}
}

// A reply that arrives after the saga was timed out must not revive it. A reply
// that leaves nothing behind (reserved, failed, declined, released) also emits
// no command and writes nothing.
func TestSagaHandlers_IgnoreHarmlessRepliesForTimedOutSaga(t *testing.T) {
	ctx := context.Background()
	handlers := map[string]func(*sagaUseCase) error{
		"InventoryReserved": func(u *sagaUseCase) error { return u.HandleInventoryReserved(ctx, "s") },
		"InventoryFailed":   func(u *sagaUseCase) error { return u.HandleInventoryFailed(ctx, "s") },
		"PaymentDeclined":   func(u *sagaUseCase) error { return u.HandlePaymentDeclined(ctx, "s", "") },
		"InventoryReleased": func(u *sagaUseCase) error { return u.HandleInventoryReleased(ctx, "s") },
	}
	for name, call := range handlers {
		t.Run(name, func(t *testing.T) {
			repo := &mockSagaRepository{
				get: func(context.Context, string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{ID: "s", Status: domain.SagaStatusTimedOut, CurrentStep: domain.StepInventory}, nil
				},
				update: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
					t.Error("a timed-out saga must not be updated")
					return nil
				},
			}
			if err := call(NewSagaUseCase(repo, repo, nil).(*sagaUseCase)); err != nil {
				t.Fatal(err)
			}
		})
	}
}

// captureLogs routes slog to a buffer for the test and returns the decoded records.
func captureLogs(t *testing.T) func() []map[string]any {
	t.Helper()
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })
	return func() []map[string]any {
		var out []map[string]any
		for _, line := range bytes.Split(bytes.TrimSpace(buf.Bytes()), []byte("\n")) {
			if len(line) == 0 {
				continue
			}
			var rec map[string]any
			if err := json.Unmarshal(line, &rec); err != nil {
				t.Fatal(err)
			}
			out = append(out, rec)
		}
		return out
	}
}

func timedOutUC() *sagaUseCase {
	r := timedOutRepo()
	return NewSagaUseCase(r, r, nil).(*sagaUseCase)
}

func timedOutRepo() *mockSagaRepository {
	return &mockSagaRepository{
		get: func(context.Context, string) (*domain.SagaInstance, error) {
			return &domain.SagaInstance{ID: "s", Status: domain.SagaStatusTimedOut, CurrentStep: domain.StepOrderCreation}, nil
		},
	}
}

// A success reply for a TIMED_OUT saga (an order created, a payment authorised)
// queues its compensation command and nothing else, in the transaction that holds
// the saga's row lock; the saga itself stays TIMED_OUT. Whatever step the saga
// timed out in makes no difference.
func TestSagaHandlers_LateSuccessQueuesCompensation(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name  string
		call  func(*sagaUseCase) error
		kind  string
		topic string
		body  map[string]any
		attrs map[string]any
	}{
		{"order created", func(u *sagaUseCase) error { return u.HandleOrderCreated(ctx, "s", "order-9") }, "order-created",
			rabbitmq.CmdOrderManagementCancel, map[string]any{"sagaId": "s", "orderId": "order-9", "reason": "SagaTimedOut"}, map[string]any{"orderId": "order-9"}},
		{"payment authorized", func(u *sagaUseCase) error { return u.HandlePaymentAuthorized(ctx, "s") }, "payment-authorized",
			rabbitmq.CmdPaymentVoid, map[string]any{"sagaId": "s", "reason": "SagaTimedOut"}, nil},
	}
	for _, step := range []domain.SagaStep{domain.StepInventory, domain.StepPayment, domain.StepOrderCreation} {
		for _, tc := range cases {
			t.Run(tc.name+" at "+string(step), func(t *testing.T) {
				records := captureLogs(t)
				var updates int
				repo := &mockSagaRepository{
					get: func(context.Context, string) (*domain.SagaInstance, error) {
						return &domain.SagaInstance{ID: "s", Status: domain.SagaStatusTimedOut, CurrentStep: step, UserID: "u-1"}, nil
					},
					update: func(_ context.Context, saga *domain.SagaInstance, events []domain.OutboxEvent) error {
						updates++
						if saga.Status != domain.SagaStatusTimedOut || saga.CurrentStep != step || saga.OrderID != nil {
							t.Errorf("the timed-out saga must not change: %+v", saga)
						}
						if len(events) != 1 || events[0].Topic != tc.topic {
							t.Fatalf("events = %+v, want exactly %s", events, tc.topic)
						}
						var body map[string]any
						if err := json.Unmarshal(events[0].Payload, &body); err != nil {
							t.Fatal(err)
						}
						if !reflect.DeepEqual(body, tc.body) {
							t.Errorf("payload = %v, want %v", body, tc.body)
						}
						if !strings.Contains(string(events[0].Headers), "u-1") {
							t.Errorf("the compensation must carry the saga's user: %s", events[0].Headers)
						}
						return nil
					},
				}
				if err := tc.call(NewSagaUseCase(repo, repo, nil).(*sagaUseCase)); err != nil {
					t.Fatal(err)
				}
				if updates != 1 || repo.locked != 1 || repo.lockedOutTx != 0 {
					t.Errorf("updates=%d locked=%d lockedOutTx=%d: want one write in the locking transaction", updates, repo.locked, repo.lockedOutTx)
				}
				recs := records()
				if len(recs) != 1 {
					t.Fatalf("got %d log records, want 1: %v", len(recs), recs)
				}
				r := recs[0]
				if r["level"] != "INFO" || r["msg"] != "Late reply for timed-out saga; queueing compensation" || r["compensation"] != tc.topic {
					t.Errorf("record = %v", r)
				}
				if r["sagaId"] != "s" || r["replyKind"] != tc.kind || r["currentStep"] != string(step) {
					t.Errorf("record fields = %v", r)
				}
				for k, v := range tc.attrs {
					if r[k] != v {
						t.Errorf("%s = %v, want %v", k, r[k], v)
					}
				}
			})
		}
	}
}

// If the compensation cannot be stored the handler fails, so the reply is
// retried instead of the orphan order or payment being forgotten.
func TestSagaHandlers_LateSuccessCompensationStoreFailureIsReturned(t *testing.T) {
	boom := errors.New("db down")
	repo := timedOutRepo()
	repo.update = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return boom }
	uc := NewSagaUseCase(repo, repo, nil)
	if err := uc.HandleOrderCreated(context.Background(), "s", "o"); !errors.Is(err, boom) {
		t.Errorf("order created: %v", err)
	}
	if err := uc.HandlePaymentAuthorized(context.Background(), "s"); !errors.Is(err, boom) {
		t.Errorf("payment authorized: %v", err)
	}
}

func TestSagaHandlers_LateHarmlessReplyLogsWarn(t *testing.T) {
	records := captureLogs(t)
	if err := timedOutUC().HandleInventoryReleased(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	recs := records()
	if len(recs) != 1 || recs[0]["level"] != "WARN" || recs[0]["replyKind"] != "inventory-released" || recs[0]["sagaId"] != "s" {
		t.Fatalf("records = %v", recs)
	}
}

// replyHandlers are the replies that advance, finish or divert a forward step,
// with the step in which each is expected and the status it leads to.
func replyHandlers(ctx context.Context) []struct {
	name string
	step domain.SagaStep
	want domain.SagaStatus
	call func(ports.SagaUseCase) error
} {
	return []struct {
		name string
		step domain.SagaStep
		want domain.SagaStatus
		call func(ports.SagaUseCase) error
	}{
		{"inventory reserved", domain.StepInventory, domain.SagaStatusInProgress, func(u ports.SagaUseCase) error { return u.HandleInventoryReserved(ctx, "s") }},
		{"payment authorized", domain.StepPayment, domain.SagaStatusInProgress, func(u ports.SagaUseCase) error { return u.HandlePaymentAuthorized(ctx, "s") }},
		{"inventory failed", domain.StepInventory, domain.SagaStatusFailed, func(u ports.SagaUseCase) error { return u.HandleInventoryFailed(ctx, "s") }},
		{"payment declined", domain.StepPayment, domain.SagaStatusCompensating, func(u ports.SagaUseCase) error { return u.HandlePaymentDeclined(ctx, "s", "") }},
		{"order created", domain.StepOrderCreation, domain.SagaStatusCompleted, func(u ports.SagaUseCase) error { return u.HandleOrderCreated(ctx, "s", "order-1") }},
	}
}

// Redelivering any forward reply changes nothing
// the second time and queues no second command or event.
func TestSagaHandlers_RedeliveryIsIdempotent(t *testing.T) {
	ctx := context.Background()
	for _, tc := range replyHandlers(ctx) {
		t.Run(tc.name, func(t *testing.T) {
			stored := &domain.SagaInstance{ID: "s", Status: domain.SagaStatusInProgress, CurrentStep: tc.step, Payload: []byte(`{"totalPriceAmount":10}`), PaymentMethodToken: testPaymentToken}
			var queued []domain.OutboxEvent
			repo := &mockSagaRepository{
				get: func(context.Context, string) (*domain.SagaInstance, error) { c := *stored; return &c, nil },
				update: func(_ context.Context, saga *domain.SagaInstance, ev []domain.OutboxEvent) error {
					c := *saga
					stored = &c
					queued = append(queued, ev...)
					return nil
				},
			}
			uc := NewSagaUseCase(repo, repo, nil)
			if err := tc.call(uc); err != nil {
				t.Fatal(err)
			}
			if stored.Status != tc.want {
				t.Fatalf("status = %s, want %s", stored.Status, tc.want)
			}
			afterFirst, eventsFirst := *stored, len(queued)

			if err := tc.call(uc); err != nil {
				t.Fatal(err)
			}
			if len(queued) != eventsFirst {
				t.Errorf("redelivery queued %d more events: %+v", len(queued)-eventsFirst, queued[eventsFirst:])
			}
			if stored.Status != afterFirst.Status || !stored.UpdatedAt.Equal(afterFirst.UpdatedAt) {
				t.Errorf("redelivery changed the saga: %+v -> %+v", afterFirst, *stored)
			}
		})
	}
}

// A reply that no longer fits the saga (it finished, is compensating, or moved to
// another step) is ignored: no write, no event, the saga is not moved back.
func TestSagaHandlers_StaleRepliesAreIgnored(t *testing.T) {
	ctx := context.Background()
	for _, tc := range replyHandlers(ctx) {
		states := []struct {
			name   string
			status domain.SagaStatus
			step   domain.SagaStep
		}{
			{"failed", domain.SagaStatusFailed, tc.step},
			{"completed", domain.SagaStatusCompleted, tc.step},
			{"compensating", domain.SagaStatusCompensating, tc.step},
			{"other step", domain.SagaStatusInProgress, domain.StepInit},
		}
		for _, st := range states {
			t.Run(tc.name+" on "+st.name, func(t *testing.T) {
				repo := &mockSagaRepository{
					get: func(context.Context, string) (*domain.SagaInstance, error) {
						return &domain.SagaInstance{ID: "s", Status: st.status, CurrentStep: st.step}, nil
					},
					update: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
						t.Error("a stale reply must not update the saga or queue events")
						return nil
					},
				}
				if err := tc.call(NewSagaUseCase(repo, repo, nil)); err != nil {
					t.Fatal(err)
				}
			})
		}
	}
}

// An ignored reply is logged: Warn, except (a) an order-created reply for any
// saga that is not COMPLETED (FAILED, COMPENSATING, or still pending but not at
// ORDER_CREATION, e.g. at PAYMENT: an order exists before payment was
// authorised) and (b) a payment-authorized reply for a saga that is neither
// pending nor COMPLETED. Those are Errors: an order or an authorised payment
// exists that the saga does not account for. A COMPLETED saga consumed both
// replies, and a pending saga already moved on past an authorized reply, so
// those redeliveries are harmless Warns.
func TestSagaHandlers_IgnoredReplyLogLevel(t *testing.T) {
	ctx := context.Background()
	cases := []struct {
		name   string
		status domain.SagaStatus
		step   domain.SagaStep // zero value: ORDER_CREATION
		call   func(ports.SagaUseCase) error
		kind   string
		level  string
	}{
		{"payment declined after FAILED", domain.SagaStatusFailed, "", func(u ports.SagaUseCase) error { return u.HandlePaymentDeclined(ctx, "s", "") }, "payment-declined", "WARN"},
		{"payment declined while COMPENSATING", domain.SagaStatusCompensating, "", func(u ports.SagaUseCase) error { return u.HandlePaymentDeclined(ctx, "s", "") }, "payment-declined", "WARN"},
		{"inventory failed after FAILED", domain.SagaStatusFailed, "", func(u ports.SagaUseCase) error { return u.HandleInventoryFailed(ctx, "s") }, "inventory-failed", "WARN"},
		{"inventory reserved after FAILED", domain.SagaStatusFailed, "", func(u ports.SagaUseCase) error { return u.HandleInventoryReserved(ctx, "s") }, "inventory-reserved", "WARN"},
		{"inventory reserved while COMPENSATING", domain.SagaStatusCompensating, "", func(u ports.SagaUseCase) error { return u.HandleInventoryReserved(ctx, "s") }, "inventory-reserved", "WARN"},
		{"inventory reserved after COMPLETED", domain.SagaStatusCompleted, "", func(u ports.SagaUseCase) error { return u.HandleInventoryReserved(ctx, "s") }, "inventory-reserved", "WARN"},
		{"inventory reserved redelivered", domain.SagaStatusInProgress, "", func(u ports.SagaUseCase) error { return u.HandleInventoryReserved(ctx, "s") }, "inventory-reserved", "WARN"},
		{"payment authorized after FAILED", domain.SagaStatusFailed, "", func(u ports.SagaUseCase) error { return u.HandlePaymentAuthorized(ctx, "s") }, "payment-authorized", "ERROR"},
		{"payment authorized while COMPENSATING", domain.SagaStatusCompensating, "", func(u ports.SagaUseCase) error { return u.HandlePaymentAuthorized(ctx, "s") }, "payment-authorized", "ERROR"},
		{"payment authorized after COMPLETED", domain.SagaStatusCompleted, "", func(u ports.SagaUseCase) error { return u.HandlePaymentAuthorized(ctx, "s") }, "payment-authorized", "WARN"},
		{"payment authorized redelivered", domain.SagaStatusInProgress, "", func(u ports.SagaUseCase) error { return u.HandlePaymentAuthorized(ctx, "s") }, "payment-authorized", "WARN"},
		{"order created after COMPLETED", domain.SagaStatusCompleted, "", func(u ports.SagaUseCase) error { return u.HandleOrderCreated(ctx, "s", "o") }, "order-created", "WARN"},
		{"order created after FAILED", domain.SagaStatusFailed, "", func(u ports.SagaUseCase) error { return u.HandleOrderCreated(ctx, "s", "o") }, "order-created", "ERROR"},
		{"order created while COMPENSATING", domain.SagaStatusCompensating, "", func(u ports.SagaUseCase) error { return u.HandleOrderCreated(ctx, "s", "o") }, "order-created", "ERROR"},
		{"order created for a pending saga not at ORDER_CREATION", domain.SagaStatusInProgress, domain.StepPayment, func(u ports.SagaUseCase) error { return u.HandleOrderCreated(ctx, "s", "o") }, "order-created", "ERROR"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			records := captureLogs(t)
			step := tc.step
			if step == "" {
				step = domain.StepOrderCreation
			}
			repo := &mockSagaRepository{get: func(context.Context, string) (*domain.SagaInstance, error) {
				return &domain.SagaInstance{ID: "s", Status: tc.status, CurrentStep: step}, nil
			}}
			if err := tc.call(NewSagaUseCase(repo, repo, nil)); err != nil {
				t.Fatal(err)
			}
			recs := records()
			if len(recs) != 1 || recs[0]["level"] != tc.level || recs[0]["replyKind"] != tc.kind || recs[0]["sagaId"] != "s" || recs[0]["status"] != string(tc.status) {
				t.Fatalf("records = %v, want one %s record for %s", recs, tc.level, tc.kind)
			}
		})
	}
}

// storedHeaders decodes the headers an outbox event is stored with.
func storedHeaders(t *testing.T, e domain.OutboxEvent) map[string]string {
	t.Helper()
	var h map[string]string
	if err := json.Unmarshal(e.Headers, &h); err != nil {
		t.Fatalf("%s headers %q: %v", e.Topic, e.Headers, err)
	}
	return h
}

// The rows of a started saga hold the identity and correlation from the request context, under the
// keys the relay replays, and never the caller's Authorization (GAP-012: a row is stored at rest).
func TestStartSaga_RowsHoldUserAndCorrelationNeverAuthorization(t *testing.T) {
	const token = "Bearer eyJ.secret.token"
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "auth0|alice")
	ctx = context.WithValue(ctx, rabbitmq.ContextKeyCorrelationID, "corr-1")
	ctx = context.WithValue(ctx, rabbitmq.Key(rabbitmq.HeaderAuthorization), token)
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{create: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error {
		events = e
		return nil
	}}
	cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil }}
	if err := NewSagaUseCase(repo, repo, cart).StartSaga(ctx, "cart-1", "saga-1", testPaymentToken); err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 {
		t.Fatalf("events = %+v, want 2", events)
	}
	for _, e := range events {
		h := storedHeaders(t, e)
		want := map[string]string{"user": "auth0|alice", "X-User-ID": "auth0|alice", "X-Correlation-ID": "corr-1"}
		if len(h) != len(want) {
			t.Errorf("%s headers = %v, want exactly %v", e.Topic, h, want)
		}
		for k, v := range want {
			if h[k] != v {
				t.Errorf("%s header %s = %q, want %q", e.Topic, k, h[k], v)
			}
		}
		for k := range h {
			if strings.EqualFold(k, "authorization") {
				t.Errorf("%s row stores %s", e.Topic, k)
			}
		}
		if strings.Contains(string(e.Headers), "secret") || strings.Contains(string(e.Payload), "secret") {
			t.Errorf("%s row holds the token: %s", e.Topic, e.Headers)
		}
	}
}

// Without a user only the correlation id is stored.
func TestStartSaga_CorrelationOnly(t *testing.T) {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyCorrelationID, "corr-2")
	var events []domain.OutboxEvent
	repo := &mockSagaRepository{create: func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error {
		events = e
		return nil
	}}
	cart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) { return map[string]any{}, nil }}
	if err := NewSagaUseCase(repo, repo, cart).StartSaga(ctx, "cart-1", "", testPaymentToken); err != nil {
		t.Fatal(err)
	}
	for _, e := range events {
		if h := storedHeaders(t, e); len(h) != 1 || h["X-Correlation-ID"] != "corr-2" {
			t.Errorf("%s headers = %v, want only X-Correlation-ID", e.Topic, h)
		}
	}
}

// The handler's own guard turns away a decline for a TIMED_OUT saga: it is not
// awaiting the payment step, so nothing moves and no release is queued. Called
// directly, bypassing inLockedTx's late-reply branch (which would intercept the
// reply first), so removing the handler guard fails this test.
func TestHandlePaymentDeclined_TimedOutSagaIgnoredByHandlerGuard(t *testing.T) {
	records := captureLogs(t)
	repo := &mockSagaRepository{update: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
		t.Error("a timed-out saga must not be written")
		return nil
	}}
	saga := &domain.SagaInstance{ID: "s", Status: domain.SagaStatusTimedOut, CurrentStep: domain.StepPayment}
	u := NewSagaUseCase(repo, repo, nil).(*sagaUseCase)
	if err := u.handlePaymentDeclined(context.Background(), saga, ""); err != nil {
		t.Fatal(err)
	}
	if saga.Status != domain.SagaStatusTimedOut || saga.CurrentStep != domain.StepPayment {
		t.Errorf("saga = %+v, want unchanged", saga)
	}
	recs := records()
	if len(recs) != 1 || recs[0]["level"] != "WARN" || recs[0]["msg"] != "Ignoring reply that does not fit the saga's state" {
		t.Errorf("records = %v, want one Warn from the handler guard", recs)
	}
}

func quoteFixture() domain.AcceptedQuote {
	return domain.AcceptedQuote{
		QuoteID: "quote-1", CartID: "cart-1", CartVersion: 2, CustomerID: "u1",
		Items:  []domain.QuoteItem{{ID: "i1", OfferingID: "o1", Quantity: 2, UnitAmount: 10, Currency: "EUR"}},
		Totals: domain.QuoteTotals{Net: 20, Tax: 4, Gross: 24, TaxRate: 0.2, Currency: "EUR"},
	}
}

func TestStartSagaFromQuote(t *testing.T) {
	ctx := context.WithValue(context.Background(), rabbitmq.ContextKeyUserID, "user-7")
	failCart := &mockCartClient{getCart: func(context.Context, string) (map[string]any, error) {
		t.Error("the live cart must not be fetched for a quote")
		return nil, nil
	}}

	approve := &mockCreditClient{decision: domain.CreditApproved}

	t.Run("starts the saga under the quote id from the quote's snapshot", func(t *testing.T) {
		var saga *domain.SagaInstance
		var evts []domain.OutboxEvent
		repo := &mockSagaRepository{create: func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
			saga, evts = s, e
			return nil
		}}
		if _, err := NewSagaUseCase(repo, repo, failCart, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
			t.Fatal(err)
		}
		if saga.ID != "quote-1" || saga.CartID != "cart-1" || saga.UserID != "user-7" || saga.CurrentStep != domain.StepInventory {
			t.Errorf("saga = %+v", saga)
		}
		var cart map[string]any
		_ = json.Unmarshal(saga.Payload, &cart)
		if cart["totalPriceAmount"] != 24.0 || cart["quoteId"] != "quote-1" {
			t.Errorf("payload = %s", saga.Payload)
		}
		reserve := eventFor(t, evts, rabbitmq.CmdInventoryResourceReserve)
		var cmd map[string]any
		_ = json.Unmarshal(reserve.Payload, &cmd)
		if cmd["sagaId"] != "quote-1" || len(cmd["items"].([]any)) != 1 {
			t.Errorf("reserve command = %s", reserve.Payload)
		}
		requireContract(t, "inventory.json", reserve, "payload")
	})

	t.Run("a redelivery of the event starts nothing, whatever the saga's state", func(t *testing.T) {
		for _, status := range []domain.SagaStatus{domain.SagaStatusInProgress, domain.SagaStatusCompleted, domain.SagaStatusFailed} {
			repo := &mockSagaRepository{
				get: func(context.Context, string) (*domain.SagaInstance, error) {
					return &domain.SagaInstance{ID: "quote-1", Status: status}, nil
				},
				create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
					t.Error("must not create a second saga")
					return nil
				},
			}
			if _, err := NewSagaUseCase(repo, repo, failCart, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
				t.Errorf("status %s: %v", status, err)
			}
		}
	})

	matchingPayload := json.RawMessage(`{"version":2,"totalPriceAmount":24,"totalPriceCurrency":"EUR "}`)

	t.Run("a cart that already has a running saga: the quote id becomes its alias", func(t *testing.T) {
		var aliasID, aliasTo string
		repo := &mockSagaRepository{
			getByCartID: func(context.Context, string) (*domain.SagaInstance, error) {
				return &domain.SagaInstance{ID: "cart-saga", Status: domain.SagaStatusInProgress, Payload: matchingPayload}, nil
			},
			createAlias: func(_ context.Context, a, s string) error { aliasID, aliasTo = a, s; return nil },
		}
		if _, err := NewSagaUseCase(repo, repo, failCart, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
			t.Fatal(err)
		}
		if aliasID != "quote-1" || aliasTo != "cart-saga" {
			t.Errorf("alias = %q -> %q", aliasID, aliasTo)
		}
	})

	t.Run("a failing lookup or create is returned so the event is redelivered", func(t *testing.T) {
		repo := &mockSagaRepository{get: func(context.Context, string) (*domain.SagaInstance, error) { return nil, errors.New("db") }}
		if _, err := NewSagaUseCase(repo, repo, failCart, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err == nil {
			t.Error("lookup error swallowed")
		}
		repo = &mockSagaRepository{create: func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return errors.New("db") }}
		if _, err := NewSagaUseCase(repo, repo, failCart, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err == nil {
			t.Error("create error swallowed")
		}
	})

	t.Run("the payment step charges the quoted gross total", func(t *testing.T) {
		var saga *domain.SagaInstance
		repo := &mockSagaRepository{create: func(_ context.Context, s *domain.SagaInstance, _ []domain.OutboxEvent) error {
			saga = s
			return nil
		}}
		_, _ = NewSagaUseCase(repo, repo, failCart, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture())
		if saga.PaymentMethodToken != "" {
			t.Fatalf("a quote handover has no payment method, saga carries %q", saga.PaymentMethodToken)
		}
		saga.PaymentMethodToken = testPaymentToken // a quote that carried a method (see the next test for one that does not)
		var evts []domain.OutboxEvent
		repo.get = func(context.Context, string) (*domain.SagaInstance, error) { return saga, nil }
		repo.update = func(_ context.Context, _ *domain.SagaInstance, e []domain.OutboxEvent) error { evts = e; return nil }
		if err := NewSagaUseCase(repo, repo, failCart, WithCreditClient(approve)).HandleInventoryReserved(ctx, "quote-1"); err != nil {
			t.Fatal(err)
		}
		var pay struct {
			Amount struct {
				Value    float64 `json:"value"`
				Currency string  `json:"currency"`
			} `json:"amount"`
		}
		_ = json.Unmarshal(eventFor(t, evts, rabbitmq.CmdPaymentTransactionAuthorize).Payload, &pay)
		if pay.Amount.Value != 24 || pay.Amount.Currency != "EUR" {
			t.Errorf("amount = %+v, want 24 EUR", pay.Amount)
		}
	})
}

type mockCreditClient struct {
	decision string
	reasons  []string
	err      error
	calls    []domain.CreditRequest
	block    bool // wait for the context, like an unanswered RPC
}

func (m *mockCreditClient) Assess(ctx context.Context, req domain.CreditRequest) (domain.CreditAssessment, error) {
	m.calls = append(m.calls, req)
	if m.block {
		<-ctx.Done()
		return domain.CreditAssessment{}, ctx.Err()
	}
	return domain.CreditAssessment{Decision: m.decision, Reasons: m.reasons}, m.err
}

// rejectionRepo records what the handover wrote.
type rejectionRepo struct {
	*mockSagaRepository
	saga   *domain.SagaInstance
	events []domain.OutboxEvent
}

func newRejectionRepo() *rejectionRepo {
	r := &rejectionRepo{mockSagaRepository: &mockSagaRepository{}}
	r.create = func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
		r.saga, r.events = s, e
		return nil
	}
	return r
}

// assertRejected checks the handover ended in a FAILED saga under the quote id with the reason in
// its history and status event, and that no reserve or payment command was queued.
func assertRejected(t *testing.T, r *rejectionRepo, reason string) {
	t.Helper()
	if r.saga == nil {
		t.Fatal("no saga recorded for the rejected quote")
	}
	if r.saga.ID != "quote-1" || r.saga.Status != domain.SagaStatusFailed || r.saga.CurrentStep != domain.StepInit {
		t.Errorf("saga = %+v", r.saga)
	}
	var history []map[string]any
	if err := json.Unmarshal(r.saga.History, &history); err != nil || len(history) != 1 || history[0]["reason"] != reason {
		t.Errorf("history = %s, want reason %s", r.saga.History, reason)
	}
	if len(r.events) != 1 || r.events[0].Topic != rabbitmq.EvtOrderSagaStatusChanged {
		t.Fatalf("events = %+v, want only the status event", r.events)
	}
	var evt map[string]any
	_ = json.Unmarshal(r.events[0].Payload, &evt)
	if evt["status"] != "FAILED" || evt["reason"] != reason || evt["sagaId"] != "quote-1" {
		t.Errorf("status event = %s", r.events[0].Payload)
	}
}

func TestStartSagaFromQuote_CreditCheck(t *testing.T) {
	ctx := context.Background()

	t.Run("asks Credit Check with the customer and the quoted gross and starts the order when approved", func(t *testing.T) {
		repo := newRejectionRepo()
		credit := &mockCreditClient{decision: domain.CreditApproved}
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
			t.Fatal(err)
		}
		want := domain.CreditRequest{CustomerID: "u1", MonthlyAmount: 24, Currency: "EUR", CartID: "cart-1", OrderID: "quote-1"}
		if len(credit.calls) != 1 || credit.calls[0] != want {
			t.Errorf("credit calls = %+v, want %+v", credit.calls, want)
		}
		if repo.saga == nil || repo.saga.Status != domain.SagaStatusInProgress {
			t.Errorf("saga = %+v, want started", repo.saga)
		}
	})

	t.Run("an unset currency is scored as EUR, like the BFF", func(t *testing.T) {
		repo := newRejectionRepo()
		credit := &mockCreditClient{decision: domain.CreditApproved}
		q := quoteFixture()
		q.Totals.Currency = " "
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, q); err != nil {
			t.Fatal(err)
		}
		if credit.calls[0].Currency != "EUR" {
			t.Errorf("currency = %q", credit.calls[0].Currency)
		}
	})

	for _, tt := range []struct{ decision, reason string }{
		{domain.CreditDeclined, domain.QuoteRejectedCreditDeclined},
	} {
		t.Run(tt.decision+" ends in a FAILED saga with the reason and no side effects", func(t *testing.T) {
			repo := newRejectionRepo()
			credit := &mockCreditClient{decision: tt.decision, reasons: []string{"ARREARS_LIMIT_EXCEEDED"}}
			if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
				t.Fatalf("a decision is not a failure to retry: %v", err)
			}
			assertRejected(t, repo, tt.reason)
			if !strings.Contains(string(repo.saga.History), "ARREARS_LIMIT_EXCEEDED") {
				t.Errorf("history lacks the credit reasons: %s", repo.saga.History)
			}
		})
	}

	t.Run("fails closed: no decision is an error, nothing is started or recorded", func(t *testing.T) {
		for name, credit := range map[string]*mockCreditClient{
			"error":            {err: errors.New("broker down")},
			"unknown decision": {decision: "maybe"},
		} {
			repo := newRejectionRepo()
			if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, quoteFixture()); err == nil {
				t.Errorf("%s: want an error so the event is redelivered", name)
			}
			if repo.saga != nil {
				t.Errorf("%s: saga %+v must not be created", name, repo.saga)
			}
		}
	})

	t.Run("fails closed on a timeout", func(t *testing.T) {
		repo := newRejectionRepo()
		uc := NewSagaUseCase(repo, repo, nil, WithCreditClient(&mockCreditClient{block: true}), WithCreditTimeout(10*time.Millisecond))
		if _, err := uc.StartSagaFromQuote(ctx, quoteFixture()); !errors.Is(err, context.DeadlineExceeded) {
			t.Errorf("err = %v, want a deadline error", err)
		}
		if repo.saga != nil {
			t.Error("saga created without a decision")
		}
	})

	t.Run("fails closed when no credit client is configured", func(t *testing.T) {
		repo := newRejectionRepo()
		if _, err := NewSagaUseCase(repo, repo, nil).StartSagaFromQuote(ctx, quoteFixture()); err == nil || repo.saga != nil {
			t.Errorf("err = %v, saga = %+v", err, repo.saga)
		}
	})

	t.Run("a quote in another currency is sent to Credit Check as is and scored when it has thresholds", func(t *testing.T) {
		repo := newRejectionRepo()
		credit := &mockCreditClient{decision: domain.CreditApproved}
		q := quoteFixture()
		q.Totals.Currency = " GBP "
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, q); err != nil {
			t.Fatal(err)
		}
		if len(credit.calls) != 1 || credit.calls[0].Currency != "GBP" {
			t.Errorf("credit calls = %+v, want one in GBP", credit.calls)
		}
		if repo.saga == nil || repo.saga.Status != domain.SagaStatusInProgress {
			t.Errorf("saga = %+v, want started", repo.saga)
		}
	})

	t.Run("a currency Credit Check has no thresholds for is a permanent refusal, not a retry", func(t *testing.T) {
		repo := newRejectionRepo()
		credit := &mockCreditClient{err: fmt.Errorf("credit check: %w", domain.ErrCreditCurrencyUnsupported)}
		q := quoteFixture()
		q.Totals.Currency = "USD"
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, q); err != nil {
			t.Fatalf("a policy refusal is not a failure to retry: %v", err)
		}
		assertRejected(t, repo, domain.QuoteRejectedCreditCurrency)
		if !strings.Contains(string(repo.saga.History), "USD") {
			t.Errorf("history lacks the currency: %s", repo.saga.History)
		}
	})

	t.Run("a refusal that cannot be stored is returned for redelivery", func(t *testing.T) {
		repo := newRejectionRepo()
		repo.create = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error { return errors.New("db") }
		credit := &mockCreditClient{decision: domain.CreditDeclined}
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, quoteFixture()); err == nil {
			t.Error("error swallowed")
		}
	})
}

func TestStartSagaFromQuote_CartConflicts(t *testing.T) {
	ctx := context.Background()
	approve := &mockCreditClient{decision: domain.CreditApproved}
	active := func(payload string) func(context.Context, string) (*domain.SagaInstance, error) {
		return func(context.Context, string) (*domain.SagaInstance, error) {
			return &domain.SagaInstance{ID: "cart-saga", Status: domain.SagaStatusInProgress, Payload: json.RawMessage(payload)}, nil
		}
	}

	t.Run("a running saga for another cart version, total or currency is not the quote's order", func(t *testing.T) {
		for name, payload := range map[string]string{
			"version":              `{"version":3,"totalPriceAmount":24,"totalPriceCurrency":"EUR"}`,
			"total":                `{"version":2,"totalPriceAmount":25,"totalPriceCurrency":"EUR"}`,
			"currency":             `{"version":2,"totalPriceAmount":24,"totalPriceCurrency":"USD"}`,
			"no version":           `{"totalPriceAmount":24,"totalPriceCurrency":"EUR"}`,
			"no total":             `{"version":2}`,
			"unreadable":           `nope`,
			"version not a number": `{"version":"2","totalPriceAmount":24}`,
		} {
			repo := newRejectionRepo()
			repo.getByCartID = active(payload)
			repo.createAlias = func(context.Context, string, string) error {
				t.Errorf("%s: aliased a saga that is not the quote's", name)
				return nil
			}
			if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
				t.Fatalf("%s: %v", name, err)
			}
			assertRejected(t, repo, domain.QuoteRejectedCartMismatch)
		}
	})

	t.Run("a running saga that matches the quote is aliased without a credit check", func(t *testing.T) {
		repo := newRejectionRepo()
		repo.getByCartID = active(`{"version":2,"totalPriceAmount":24.001,"totalPriceCurrency":""}`)
		var alias string
		repo.createAlias = func(_ context.Context, a, _ string) error { alias = a; return nil }
		credit := &mockCreditClient{err: errors.New("must not be asked")}
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
			t.Fatal(err)
		}
		if alias != "quote-1" || repo.saga != nil || len(credit.calls) != 0 {
			t.Errorf("alias=%q saga=%+v credit calls=%d", alias, repo.saga, len(credit.calls))
		}
	})

	t.Run("a cart that was already checked out is refused, not ordered twice", func(t *testing.T) {
		repo := newRejectionRepo()
		repo.completed = func(context.Context, string) (*domain.SagaInstance, error) {
			return &domain.SagaInstance{ID: "old-order-saga", Status: domain.SagaStatusCompleted}, nil
		}
		credit := &mockCreditClient{decision: domain.CreditApproved}
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
			t.Fatal(err)
		}
		assertRejected(t, repo, domain.QuoteRejectedCartAlreadyOrdered)
		if !strings.Contains(string(repo.saga.History), "old-order-saga") || len(credit.calls) != 0 {
			t.Errorf("history = %s, credit calls = %d", repo.saga.History, len(credit.calls))
		}
	})

	t.Run("a cart whose earlier saga failed or timed out may still be ordered", func(t *testing.T) {
		repo := newRejectionRepo() // GetCompletedByCartID finds nothing: only COMPLETED counts
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
			t.Fatal(err)
		}
		if repo.saga == nil || repo.saga.Status != domain.SagaStatusInProgress {
			t.Errorf("saga = %+v", repo.saga)
		}
	})

	t.Run("lookup errors are returned for redelivery", func(t *testing.T) {
		boom := func(context.Context, string) (*domain.SagaInstance, error) { return nil, errors.New("db") }
		for name, set := range map[string]func(*rejectionRepo){
			"active":    func(r *rejectionRepo) { r.getByCartID = boom },
			"completed": func(r *rejectionRepo) { r.completed = boom },
		} {
			repo := newRejectionRepo()
			set(repo)
			if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err == nil {
				t.Errorf("%s: error swallowed", name)
			}
		}
	})

	t.Run("losing the race for the cart's active slot to a matching saga aliases it; to another, rejects", func(t *testing.T) {
		for payload, wantReject := range map[string]bool{
			`{"version":2,"totalPriceAmount":24,"totalPriceCurrency":"EUR"}`: false,
			`{"version":9,"totalPriceAmount":24,"totalPriceCurrency":"EUR"}`: true,
		} {
			repo := newRejectionRepo()
			calls := 0
			repo.getByCartID = func(ctx context.Context, c string) (*domain.SagaInstance, error) {
				calls++
				if calls == 1 {
					return nil, nil
				}
				return active(payload)(ctx, c)
			}
			creates := 0
			repo.create = func(_ context.Context, s *domain.SagaInstance, e []domain.OutboxEvent) error {
				creates++
				if creates == 1 {
					return domain.ErrActiveSagaExists
				}
				repo.saga, repo.events = s, e
				return nil
			}
			aliased := false
			repo.createAlias = func(context.Context, string, string) error { aliased = true; return nil }
			if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err != nil {
				t.Fatal(err)
			}
			if wantReject {
				assertRejected(t, repo, domain.QuoteRejectedCartMismatch)
			} else if !aliased {
				t.Error("matching saga not aliased")
			}
		}
	})

	t.Run("a lost race whose winner cannot be found is returned", func(t *testing.T) {
		repo := newRejectionRepo()
		repo.create = func(context.Context, *domain.SagaInstance, []domain.OutboxEvent) error {
			return domain.ErrActiveSagaExists
		}
		if _, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); !errors.Is(err, domain.ErrActiveSagaExists) {
			t.Errorf("err = %v", err)
		}
	})
}

// TestStartSagaFromQuote_ReportsTheOutcome: the handover says what it did, for the handler's log.
func TestStartSagaFromQuote_ReportsTheOutcome(t *testing.T) {
	ctx := context.Background()
	approve := &mockCreditClient{decision: domain.CreditApproved}
	run := func(repo *rejectionRepo, credit *mockCreditClient) domain.QuoteHandover {
		t.Helper()
		res, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(credit)).StartSagaFromQuote(ctx, quoteFixture())
		if err != nil {
			t.Fatal(err)
		}
		return res
	}

	if got := run(newRejectionRepo(), approve); got != (domain.QuoteHandover{Outcome: domain.QuoteHandoverStarted}) {
		t.Errorf("started: %+v", got)
	}

	repo := newRejectionRepo()
	repo.getByCartID = func(context.Context, string) (*domain.SagaInstance, error) {
		return &domain.SagaInstance{ID: "cart-saga", Payload: json.RawMessage(`{"version":2,"totalPriceAmount":24,"totalPriceCurrency":"EUR"}`)}, nil
	}
	repo.createAlias = func(context.Context, string, string) error { return nil }
	if got := run(repo, approve); got.Outcome != domain.QuoteHandoverFolded {
		t.Errorf("folded: %+v", got)
	}
	repo.createAlias = func(context.Context, string, string) error { return errors.New("db down") }
	if res, err := NewSagaUseCase(repo, repo, nil, WithCreditClient(approve)).StartSagaFromQuote(ctx, quoteFixture()); err == nil || res != (domain.QuoteHandover{}) {
		t.Errorf("alias failure: %+v, %v; want the error and no outcome", res, err)
	}

	if got := run(newRejectionRepo(), &mockCreditClient{decision: domain.CreditDeclined}); got != (domain.QuoteHandover{Outcome: domain.QuoteHandoverRejected, Reason: domain.QuoteRejectedCreditDeclined}) {
		t.Errorf("rejected: %+v", got)
	}

	repo = newRejectionRepo()
	repo.get = func(context.Context, string) (*domain.SagaInstance, error) {
		return &domain.SagaInstance{ID: "quote-1"}, nil
	}
	if got := run(repo, approve); got.Outcome != domain.QuoteHandoverDuplicate {
		t.Errorf("duplicate: %+v", got)
	}
}

// testPaymentToken is a provider token as the mock hosted capture issues them (valid per
// paymenttoken.Validate); tests that drive a saga through its PAYMENT step start it with one.
const testPaymentToken = "tok_mock_visa_4242"
