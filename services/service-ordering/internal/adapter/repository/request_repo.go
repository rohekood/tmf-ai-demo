package repository

import (
	"context"
	"errors"

	"gorm.io/gorm"

	"tmf/services/service-ordering/internal/core/domain"
)

// CreateRequests stores the resource order requests of a new order.
func (r *Repo) CreateRequests(ctx context.Context, reqs []domain.ResourceRequest) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	rows := make([]ResourceRequestModel, len(reqs))
	for i, q := range reqs {
		rows[i] = requestModel(q)
	}
	return tx.Create(&rows).Error
}

// FindRequest returns the request with the external id, domain.ErrNotFound when there is none.
func (r *Repo) FindRequest(ctx context.Context, externalID string) (domain.ResourceRequest, error) {
	var m ResourceRequestModel
	err := GetTx(ctx, r.db).First(&m, "external_id = ?", externalID).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.ResourceRequest{}, domain.ErrNotFound
	}
	if err != nil {
		return domain.ResourceRequest{}, err
	}
	return m.toDomain()
}

// ListRequests returns the requests of the service order in the order of its items.
func (r *Repo) ListRequests(ctx context.Context, serviceOrderID string) ([]domain.ResourceRequest, error) {
	var rows []ResourceRequestModel
	err := GetTx(ctx, r.db).Model(&ResourceRequestModel{}).
		Joins("JOIN service_order_items ON service_order_items.service_order_id = resource_requests.service_order_id AND service_order_items.item_id = resource_requests.item_id").
		Where("resource_requests.service_order_id = ?", serviceOrderID).Order("service_order_items.position").Find(&rows).Error
	if err != nil {
		return nil, err
	}
	out := make([]domain.ResourceRequest, len(rows))
	for i, m := range rows {
		if out[i], err = m.toDomain(); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// SaveRequest stores the state and reason of the request.
func (r *Repo) SaveRequest(ctx context.Context, q domain.ResourceRequest) error {
	tx, err := WriteTx(ctx)
	if err != nil {
		return err
	}
	res := tx.Model(&ResourceRequestModel{}).Where("external_id = ?", q.ExternalID).
		Updates(map[string]any{"state": q.State, "reason": q.Reason, "updated_at": q.UpdatedAt})
	if res.Error != nil {
		return res.Error
	}
	if res.RowsAffected == 0 {
		return domain.ErrNotFound
	}
	return nil
}
