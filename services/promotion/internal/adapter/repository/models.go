package repository

import (
	"time"

	"tmf/services/promotion/internal/core/domain"
)

// PromotionModel is the promotions row.
type PromotionModel struct {
	ID              string `gorm:"primaryKey"`
	Name            string
	Description     string
	PromotionType   string
	LifecycleStatus string
	ValidForStart   *time.Time
	ValidForEnd     *time.Time
	LastUpdate      time.Time
	CreatedAt       time.Time
}

// TableName is the table of the model.
func (PromotionModel) TableName() string { return "promotions" }

// PatternModel is a promotion_patterns row.
type PatternModel struct {
	PromotionID string `gorm:"primaryKey"`
	Position    int    `gorm:"primaryKey;autoIncrement:false"`
	Name        string
	Description string
	Priority    *int
}

// TableName is the table of the model.
func (PatternModel) TableName() string { return "promotion_patterns" }

// ActionModel is a promotion_actions row. OfferingID is nil for an action of every offering.
type ActionModel struct {
	PromotionID     string `gorm:"primaryKey"`
	PatternPosition int    `gorm:"primaryKey;autoIncrement:false"`
	Position        int    `gorm:"primaryKey;autoIncrement:false"`
	ActionType      string
	ActionValue     string
	OfferingID      *string
}

// TableName is the table of the model.
func (ActionModel) TableName() string { return "promotion_actions" }

func promotionModel(p *domain.Promotion) PromotionModel {
	return PromotionModel{
		ID: p.ID, Name: p.Name, Description: p.Description, PromotionType: p.PromotionType,
		LifecycleStatus: p.LifecycleStatus, ValidForStart: p.ValidFor.StartDateTime,
		ValidForEnd: p.ValidFor.EndDateTime, LastUpdate: p.LastUpdate,
	}
}

func patternModels(p *domain.Promotion) ([]PatternModel, []ActionModel) {
	var patterns []PatternModel
	var actions []ActionModel
	for i, pt := range p.Patterns {
		patterns = append(patterns, PatternModel{PromotionID: p.ID, Position: i, Name: pt.Name, Description: pt.Description, Priority: pt.Priority})
		for j, a := range pt.Actions {
			m := ActionModel{PromotionID: p.ID, PatternPosition: i, Position: j, ActionType: a.Type, ActionValue: a.Value}
			if a.OfferingID != "" {
				id := a.OfferingID
				m.OfferingID = &id
			}
			actions = append(actions, m)
		}
	}
	return patterns, actions
}

func (m PromotionModel) toDomain(patterns []PatternModel, actions []ActionModel) *domain.Promotion {
	out := &domain.Promotion{
		ID: m.ID, Name: m.Name, Description: m.Description, PromotionType: m.PromotionType,
		LifecycleStatus: m.LifecycleStatus,
		ValidFor:        domain.TimePeriod{StartDateTime: utc(m.ValidForStart), EndDateTime: utc(m.ValidForEnd)},
		LastUpdate:      m.LastUpdate.UTC(),
	}
	for _, pt := range patterns {
		dp := domain.Pattern{Name: pt.Name, Description: pt.Description, Priority: pt.Priority}
		for _, a := range actions {
			if a.PatternPosition != pt.Position {
				continue
			}
			da := domain.Action{Type: a.ActionType, Value: a.ActionValue}
			if a.OfferingID != nil {
				da.OfferingID = *a.OfferingID
			}
			dp.Actions = append(dp.Actions, da)
		}
		out.Patterns = append(out.Patterns, dp)
	}
	return out
}

// utc returns t in UTC (the driver hands times back in the session's zone); nil stays nil.
func utc(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}
