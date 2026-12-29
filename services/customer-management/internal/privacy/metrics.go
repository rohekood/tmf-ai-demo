package privacy

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"tmf/services/customer-management/internal/domain"
)

var (
	pendingDesc = prometheus.NewDesc("customer_erasures_pending",
		"Erasure requests that are not complete (committed or deleted, waiting for confirmations).", nil, nil)
	overdueDesc = prometheus.NewDesc("customer_erasures_overdue",
		"Erasure requests not complete after the reporting period (72 hours): the alert fires when this is above 0.", nil, nil)
)

// Collector reads the gauges from the completion ledger at scrape time, so they are always current
// and a dead worker cannot leave a stale zero. A failed read emits an invalid metric (the scrape
// reports the error) instead of a made-up value.
type Collector struct {
	store       domain.ErasureStore
	reportAfter time.Duration
	timeout     time.Duration
}

// NewCollector builds the collector; reportAfter is the alert threshold (DefaultReportAfter).
func NewCollector(store domain.ErasureStore, reportAfter time.Duration) *Collector {
	return &Collector{store: store, reportAfter: reportAfter, timeout: 5 * time.Second}
}

// Describe implements prometheus.Collector.
func (c *Collector) Describe(ch chan<- *prometheus.Desc) {
	ch <- pendingDesc
	ch <- overdueDesc
}

// Collect implements prometheus.Collector.
func (c *Collector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	pending, overdue, err := c.store.Counts(ctx, c.reportAfter)
	if err != nil {
		slog.Error("failed to read the erasure gauges", "error", err)
		ch <- prometheus.NewInvalidMetric(pendingDesc, err)
		ch <- prometheus.NewInvalidMetric(overdueDesc, err)
		return
	}
	ch <- prometheus.MustNewConstMetric(pendingDesc, prometheus.GaugeValue, float64(pending))
	ch <- prometheus.MustNewConstMetric(overdueDesc, prometheus.GaugeValue, float64(overdue))
}
