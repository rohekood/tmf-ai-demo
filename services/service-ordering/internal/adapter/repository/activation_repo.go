package repository

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"tmf/services/service-ordering/internal/core/domain"
)

// CreateActivations stores the activation requests of an order.
func (r *Repo) CreateActivations(ctx context.Context, acts []domain.Activation) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	rows := make([]ActivationModel, len(acts))
	for i, a := range acts {
		rows[i] = activationModel(a)
	}
	return tx.Create(&rows).Error
}

// FindActivation returns the activation with the external id, domain.ErrNotFound when there is none.
func (r *Repo) FindActivation(ctx context.Context, externalID string) (domain.Activation, error) {
	var m ActivationModel
	err := GetTx(ctx, r.db).First(&m, "external_id = ?", externalID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Activation{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.Activation{}, err
	}
	return m.toDomain(), nil
}

// ListActivations returns the activations of the service order in the order of its items.
func (r *Repo) ListActivations(ctx context.Context, serviceOrderID string) ([]domain.Activation, error) {
	var rows []ActivationModel
	err := GetTx(ctx, r.db).Model(&ActivationModel{}).
		Joins("JOIN service_order_items ON service_order_items.service_order_id = activation_requests.service_order_id AND service_order_items.item_id = activation_requests.item_id").
		Where("activation_requests.service_order_id = ?", serviceOrderID).Order("service_order_items.position").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]domain.Activation, len(rows))
	for i, m := range rows {
		out[i] = m.toDomain()
	}
	return out, nil
}

// SaveActivation stores the state and reason of the activation.
func (r *Repo) SaveActivation(ctx context.Context, a domain.Activation) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&ActivationModel{}).Where("external_id = ?", a.ExternalID).
		Updates(map[string]any{"state": a.State, "reason": a.Reason, "updated_at": a.UpdatedAt})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}
