package domain_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"tmf/services/service-ordering/internal/core/domain"
)

func orderWith(action string, cs ...domain.Characteristic) domain.Order {
	return domain.Order{Items: []domain.OrderItem{
		{ID: "i1", Action: action},
		{ID: "i2", Action: action, Characteristics: cs},
	}}
}

func TestOrder_InstallationRequiredByTheCharacteristicOfAnAddItem(t *testing.T) {
	yes := domain.Characteristic{Name: domain.InstallationRequiredCharacteristic, Value: "true"}
	for name, c := range map[string]struct {
		order domain.Order
		want  bool
	}{
		"true":                {orderWith(domain.ActionAdd, yes), true},
		"any case and spaces": {orderWith(domain.ActionAdd, domain.Characteristic{Name: yes.Name, Value: " TRUE "}), true},
		"false":               {orderWith(domain.ActionAdd, domain.Characteristic{Name: yes.Name, Value: "false"}), false},
		"another name":        {orderWith(domain.ActionAdd, domain.Characteristic{Name: "Visit", Value: "true"}), false},
		"no characteristic":   {orderWith(domain.ActionAdd), false},
		"a termination":       {orderWith(domain.ActionDelete, yes), false},
		"no items":            {domain.Order{}, false},
	} {
		t.Run(name, func(t *testing.T) { assert.Equal(t, c.want, c.order.InstallationRequired()) })
	}
}

func TestInstallationCommand_Validate(t *testing.T) {
	ok := domain.InstallationCommand{OrderID: "po-1", WorkOrderID: "wo-1"}
	require.NoError(t, ok.Validate())
	for name, c := range map[string]domain.InstallationCommand{
		"no order":        {WorkOrderID: "wo-1"},
		"no work order":   {OrderID: "po-1"},
		"long order":      {OrderID: strings.Repeat("x", 129), WorkOrderID: "wo-1"},
		"long work order": {OrderID: "po-1", WorkOrderID: strings.Repeat("x", 129)},
	} {
		assert.ErrorIs(t, c.Validate(), domain.ErrInvalidRequest, name)
	}
}

func TestNewInstallation_KeepsTheVisitDateAndStampsTheRecording(t *testing.T) {
	done := time.Date(2026, 12, 30, 10, 0, 0, 123456789, time.FixedZone("x", 3600))
	now := time.Date(2026, 12, 31, 1, 2, 3, 123456789, time.UTC)

	got := domain.NewInstallation(domain.InstallationCommand{OrderID: "po-1", WorkOrderID: "wo-1", CompletedAt: done}, now)

	assert.Equal(t, domain.Installation{
		OrderID: "po-1", WorkOrderID: "wo-1",
		CompletedAt: time.Date(2026, 12, 30, 9, 0, 0, 123456000, time.UTC), RecordedAt: time.Date(2026, 12, 31, 1, 2, 3, 123456000, time.UTC),
	}, got)
}
