// Package usecase implements the billing account and payment use cases.
package usecase

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"tmf/services/account-payment/internal/core/domain"
	"tmf/services/account-payment/internal/core/ports"
)

type useCase struct {
	repo    ports.Repository
	gateway ports.Gateway
	now     func() time.Time
}

// New returns the use cases over their repository and payment gateway.
func New(repo ports.Repository, gateway ports.Gateway) ports.UseCase {
	return &useCase{repo: repo, gateway: gateway, now: time.Now}
}

func (u *useCase) CreateAccount(ctx context.Context, customerID, name, description string) (domain.Account, error) {
	a, err := domain.NewAccount(customerID, name, description, u.now())
	if err != nil {
		return domain.Account{}, err
	}
	if err := u.repo.CreateAccount(ctx, a); err != nil {
		return domain.Account{}, err
	}
	return a, nil
}

func (u *useCase) GetAccount(ctx context.Context, id string) (domain.Account, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Account{}, domain.ErrNotFound
	}
	return u.repo.GetAccount(ctx, id)
}

func (u *useCase) ListAccounts(ctx context.Context, customerID string, offset, limit int) ([]domain.Account, error) {
	return u.repo.ListAccounts(ctx, customerID, offset, limit)
}

func (u *useCase) GetPayment(ctx context.Context, id string) (domain.Payment, error) {
	if _, err := uuid.Parse(id); err != nil {
		return domain.Payment{}, domain.ErrNotFound
	}
	return u.repo.GetPayment(ctx, id)
}

func (u *useCase) ListPayments(ctx context.Context, accountID string, offset, limit int) ([]domain.Payment, error) {
	if _, err := uuid.Parse(accountID); err != nil && accountID != "" {
		return []domain.Payment{}, nil // no account has that id, so it has no payments
	}
	return u.repo.ListPayments(ctx, accountID, offset, limit)
}

// CapturePayment looks the key up first, so a retry never reaches the gateway; the gateway is
// asked only for a key not seen before, and the answer is stored whatever it is (a declined
// payment is a result too). If a concurrent request with the same key stored its payment first,
// the save returns that payment and the request is judged against it like any later retry. A
// gateway error stores nothing, so the client's retry with the same key asks the gateway again.
func (u *useCase) CapturePayment(ctx context.Context, req domain.CaptureRequest) (domain.Payment, bool, error) {
	if err := req.Validate(); err != nil {
		return domain.Payment{}, false, err
	}
	if _, err := u.GetAccount(ctx, req.AccountID); err != nil {
		if errors.Is(err, domain.ErrNotFound) {
			return domain.Payment{}, false, domain.ErrUnknownAccount
		}
		return domain.Payment{}, false, err
	}

	existing, err := u.repo.GetPaymentByKey(ctx, req.AccountID, req.IdempotencyKey)
	if err == nil {
		return replay(existing, req)
	}
	if !errors.Is(err, domain.ErrNotFound) {
		return domain.Payment{}, false, err
	}

	res, err := u.gateway.Capture(ctx, req)
	if err != nil {
		return domain.Payment{}, false, fmt.Errorf("payment gateway: %w", err)
	}
	p, created, err := u.repo.SavePayment(ctx, domain.NewPayment(req, res, u.now()))
	if err != nil {
		return domain.Payment{}, false, err
	}
	if created {
		return p, false, nil
	}
	return replay(p, req)
}

// replay returns the payment a key already captured when req is the same request, else
// domain.ErrKeyReused.
func replay(existing domain.Payment, req domain.CaptureRequest) (domain.Payment, bool, error) {
	if existing.RequestHash != req.Hash() {
		return domain.Payment{}, false, domain.ErrKeyReused
	}
	return existing, true, nil
}
