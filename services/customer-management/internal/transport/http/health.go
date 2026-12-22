package http

import (
	"encoding/json"
	"log/slog"
	"net/http"

	"github.com/prometheus/client_golang/prometheus/promhttp"
	amqp "github.com/rabbitmq/amqp091-go"
	"gorm.io/gorm"
)

type HealthHandler struct {
	db *gorm.DB
	// rabbitConn returns the current broker connection (nil or closed means disconnected).
	rabbitConn func() *amqp.Connection
}

func NewHealthHandler(db *gorm.DB, rabbitConn *amqp.Connection) *HealthHandler {
	return NewSupervisedHealthHandler(db, func() *amqp.Connection { return rabbitConn })
}

// NewSupervisedHealthHandler reports the connection rabbitConn returns at request time, so the
// health follows a connection that is replaced after a broker connection loss.
func NewSupervisedHealthHandler(db *gorm.DB, rabbitConn func() *amqp.Connection) *HealthHandler {
	return &HealthHandler{
		db:         db,
		rabbitConn: rabbitConn,
	}
}

func (h *HealthHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	status := "UP"
	details := make(map[string]string)

	// Check DB
	sqlDB, err := h.db.DB()
	if err != nil || sqlDB.Ping() != nil {
		status = "DOWN"
		details["database"] = "unreachable"
	} else {
		details["database"] = "connected"
	}

	// Check RabbitMQ
	if conn := h.rabbitConn(); conn == nil || conn.IsClosed() {
		status = "DOWN"
		details["rabbitmq"] = "disconnected"
	} else {
		details["rabbitmq"] = "connected"
	}

	w.Header().Set("Content-Type", "application/json")
	if status == "DOWN" {
		w.WriteHeader(http.StatusServiceUnavailable)
	} else {
		w.WriteHeader(http.StatusOK)
	}

	if err := json.NewEncoder(w).Encode(map[string]any{
		"status":  status,
		"details": details,
	}); err != nil {
		slog.Error("failed to encode health response", "error", err)
	}
}

func MetricsHandler() http.Handler {
	return promhttp.Handler()
}
