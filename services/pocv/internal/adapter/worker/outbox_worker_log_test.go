package worker

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"tmf/services/pocv/internal/adapter/repository"
)

func TestOutboxWorker_PublishFailureLogsStructuredFields(t *testing.T) {
	var buf bytes.Buffer
	prev := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&buf, nil)))
	t.Cleanup(func() { slog.SetDefault(prev) })

	db := setupTestDB(t)
	t.Cleanup(func() { db.Where("1 = 1").Delete(&repository.OutboxEventModel{}) })
	id := [16]byte{0xA1}
	if err := db.Create(&repository.OutboxEventModel{ID: id, Topic: "t", Payload: []byte(`{}`), Status: repository.StatusPending, CreatedAt: time.Now()}).Error; err != nil {
		t.Fatal(err)
	}
	w := NewOutboxWorker(db, &mockPublisher{publish: func(context.Context, string, string, any) error { return errors.New("broker down") }}, "ex")

	w.processBatch(context.Background())

	out := buf.String()
	for _, want := range []string{"level=ERROR", `msg="POCV: failed to publish outbox event"`, "event_id=", `error="broker down"`} {
		if !strings.Contains(out, want) {
			t.Errorf("log missing %s: %s", want, out)
		}
	}
}
