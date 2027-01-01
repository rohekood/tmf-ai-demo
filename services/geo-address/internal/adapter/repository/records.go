package repository

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"gorm.io/gorm"

	"tmf/services/geo-address/internal/core/domain"
	"tmf/services/geo-address/internal/core/ports"
)

// Records is the PostgreSQL store of the validations and checks the API answered. Every error it
// returns names the failed operation and carries the driver's message, never the parameters, so
// no address reaches a log through it.
type Records struct {
	db        *gorm.DB
	retention time.Duration
	batch     int
}

var _ ports.Records = (*Records)(nil)

// NewRecords returns the store over db.
func NewRecords(db *gorm.DB, opts ...RecordsOption) *Records {
	r := &Records{db: db, retention: domain.RetentionDefault, batch: defaultPruneBatch}
	for _, o := range opts {
		o(r)
	}
	return r
}

// SaveValidation stores v under a new random id.
func (r *Records) SaveValidation(ctx context.Context, v domain.Validation) (domain.Validation, error) {
	v.ID = domain.NewResourceID()
	row := ValidationTable{
		ID: v.ID, State: v.State, Result: v.Result, ValidationDate: v.Date,
		Failures: encodeList(v.Failures), Missing: encodeList(v.Missing), Alternatives: encodeList(v.Alternatives),
		ProvideAlternative: v.ProvideAlternative,
		Street:             v.Submitted.Street, Number: v.Submitted.Number, City: v.Submitted.City, Zip: v.Submitted.Zip, Country: v.Submitted.Country,
	}
	if v.AddressID != "" {
		row.AddressID = &v.AddressID
	}
	if err := withAuditUser(ctx, r.db, func(tx *gorm.DB) error { return tx.Create(&row).Error }); err != nil {
		return domain.Validation{}, fmt.Errorf("db save validation failed: %w", err)
	}
	return v, nil
}

// encodeList is the JSON array of a list, [] for none.
func encodeList[T any](l []T) string {
	if len(l) == 0 {
		return "[]"
	}
	raw, _ := json.Marshal(l) // strings only: cannot fail to encode
	return string(raw)
}

// FindValidation returns the validation; an id that is not a canonical UUID is unknown without
// asking the database, and so is an expired one (made longer ago than the retention period),
// whether or not the pruner has deleted it yet. Age is measured as Prune measures it: from
// validation_date, against the database clock, with the same period.
func (r *Records) FindValidation(ctx context.Context, id string) (domain.Validation, error) {
	if !domain.IsResourceID(id) {
		return domain.Validation{}, domain.ErrUnknownResource
	}
	var row ValidationTable
	err := r.db.WithContext(ctx).First(&row, "id = ? AND validation_date >= now() - make_interval(secs => ?)", id, r.retention.Seconds()).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Validation{}, domain.ErrUnknownResource
	}
	if err != nil {
		return domain.Validation{}, fmt.Errorf("db find validation failed: %w", err)
	}
	v := domain.Validation{
		ID: row.ID, State: row.State, Result: row.Result, Date: row.ValidationDate.UTC(), ProvideAlternative: row.ProvideAlternative,
		Submitted: domain.Address{Street: row.Street, Number: row.Number, City: row.City, Zip: row.Zip, Country: row.Country},
	}
	for _, c := range []struct {
		raw  string
		into any
		what string
	}{{row.Failures, &v.Failures, "failures"}, {row.Missing, &v.Missing, "missing fields"}, {row.Alternatives, &v.Alternatives, "alternatives"}} {
		if err := json.Unmarshal([]byte(c.raw), c.into); err != nil {
			return domain.Validation{}, fmt.Errorf("decode stored %s: %w", c.what, err)
		}
	}
	if len(v.Failures) == 0 {
		v.Failures = nil
	}
	if len(v.Missing) == 0 {
		v.Missing = nil
	}
	if len(v.Alternatives) == 0 {
		v.Alternatives = nil
	}
	if row.AddressID != nil {
		v.AddressID = *row.AddressID
	}
	return v, nil
}

// SaveCheck stores c and its items in one transaction under a new random id.
func (r *Records) SaveCheck(ctx context.Context, c domain.Check) (domain.Check, error) {
	c.ID = domain.NewResourceID()
	items := make([]CheckItemTable, len(c.Items))
	for i, it := range c.Items {
		items[i] = CheckItemTable{
			CheckID: c.ID, Position: i, ItemID: it.ID, SpecificationID: it.SpecificationID, Role: it.Role,
			Street: it.Address.Street, Number: it.Address.Number, City: it.Address.City, Zip: it.Address.Zip, Country: it.Address.Country,
			Result: it.Result(), ZoneID: it.Zone, Technology: it.Technology, ReasonCode: it.Reason, ReasonLabel: it.Label,
		}
	}
	err := withAuditUser(ctx, r.db, func(tx *gorm.DB) error {
		if err := tx.Create(&CheckTable{ID: c.ID, State: c.State, EffectiveDate: c.Date}).Error; err != nil {
			return err
		}
		if len(items) == 0 {
			return nil
		}
		return tx.Create(&items).Error
	})
	if err != nil {
		return domain.Check{}, fmt.Errorf("db save check failed: %w", err)
	}
	return c, nil
}

// FindCheck returns the check with its items; an id that is not a canonical UUID is unknown
// without asking the database, and so is an expired one (effective_date older than the retention
// period, measured as Prune does), whether or not the pruner has deleted it yet.
func (r *Records) FindCheck(ctx context.Context, id string) (domain.Check, error) {
	if !domain.IsResourceID(id) {
		return domain.Check{}, domain.ErrUnknownResource
	}
	var row CheckTable
	err := r.db.WithContext(ctx).First(&row, "id = ? AND effective_date >= now() - make_interval(secs => ?)", id, r.retention.Seconds()).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return domain.Check{}, domain.ErrUnknownResource
	}
	if err != nil {
		return domain.Check{}, fmt.Errorf("db find check failed: %w", err)
	}
	checks, err := r.withItems(ctx, []CheckTable{row})
	if err != nil {
		return domain.Check{}, err
	}
	return checks[0], nil
}

// ListChecks returns the page of checks the filter selects, newest first (id breaks ties), with
// their items, and how many checks the filter matches in all. A spec and a result in the filter
// must hold for the same item.
func (r *Records) ListChecks(ctx context.Context, f domain.CheckFilter) ([]domain.Check, int, error) {
	db := r.db.WithContext(ctx)
	q := db.Model(&CheckTable{})
	if f.SpecificationID != "" || f.Result != "" {
		items := db.Model(&CheckItemTable{}).Select("1").Where("check_id = service_qualification_checks.id")
		if f.SpecificationID != "" {
			items = items.Where("specification_id = ?", f.SpecificationID)
		}
		if f.Result != "" {
			items = items.Where("result = ?", f.Result)
		}
		q = q.Where("EXISTS (?)", items)
	}
	var total int64
	if err := q.Count(&total).Error; err != nil {
		return nil, 0, fmt.Errorf("db count checks failed: %w", err)
	}
	var rows []CheckTable
	if err := q.Order("effective_date DESC, id").Limit(f.Limit).Offset(f.Offset).Find(&rows).Error; err != nil {
		return nil, 0, fmt.Errorf("db list checks failed: %w", err)
	}
	checks, err := r.withItems(ctx, rows)
	if err != nil {
		return nil, 0, err
	}
	return checks, int(total), nil
}

// withItems loads the items of the check rows with one query and assembles the checks in the
// order of rows.
func (r *Records) withItems(ctx context.Context, rows []CheckTable) ([]domain.Check, error) {
	checks := make([]domain.Check, len(rows))
	if len(rows) == 0 {
		return checks, nil
	}
	index := make(map[string]int, len(rows))
	ids := make([]string, len(rows))
	for i, row := range rows {
		index[row.ID], ids[i] = i, row.ID
		checks[i] = domain.Check{ID: row.ID, State: row.State, Date: row.EffectiveDate.UTC()}
	}
	var items []CheckItemTable
	if err := r.db.WithContext(ctx).Where("check_id IN ?", ids).Order("check_id, position").Find(&items).Error; err != nil {
		return nil, fmt.Errorf("db load check items failed: %w", err)
	}
	for _, it := range items {
		c := &checks[index[it.CheckID]]
		c.Items = append(c.Items, domain.CheckItem{
			ID: it.ItemID, SpecificationID: it.SpecificationID, Role: it.Role,
			Address:  domain.Address{Street: it.Street, Number: it.Number, City: it.City, Zip: it.Zip, Country: it.Country},
			Feasible: it.Result == domain.ResultQualified, Zone: it.ZoneID, Technology: it.Technology,
			Reason: it.ReasonCode, Label: it.ReasonLabel,
		})
	}
	return checks, nil
}
