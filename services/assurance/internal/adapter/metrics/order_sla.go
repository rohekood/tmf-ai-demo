// Package metrics exposes Assurance's Prometheus gauges.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/collectors"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"tmf/services/assurance/internal/core/ports"
)

var (
	pendingDesc = prometheus.NewDesc("assurance_order_sla_pending",
		"B2B order SLA rows still pending: placed orders whose customer Customer Management has not classified yet (retried with no cap).", nil, nil)
	oldestDesc = prometheus.NewDesc("assurance_order_sla_pending_oldest_age_seconds",
		"Age, in seconds, of the oldest pending order SLA row since its order was placed; 0 when none is pending. An order has no SLA clock until it is classified, so a growing value means Customer Management is down or misconfigured.", nil, nil)
)

// OrderSLACollector reads the gauges of the pending order SLA rows at scrape time, so they are
// always current and a dead monitor cannot leave a stale zero. A failed read emits an invalid
// metric (the scrape reports the error) instead of a made-up value.
type OrderSLACollector struct {
	stats   ports.OrderSLAStats
	now     func() time.Time
	timeout time.Duration
}

var _ prometheus.Collector = (*OrderSLACollector)(nil)

// NewOrderSLACollector returns the collector over stats.
func NewOrderSLACollector(stats ports.OrderSLAStats) *OrderSLACollector {
	return &OrderSLACollector{stats: stats, now: time.Now, timeout: 5 * time.Second}
}

// Describe implements prometheus.Collector.
func (c *OrderSLACollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- pendingDesc
	ch <- oldestDesc
}

// Collect implements prometheus.Collector.
func (c *OrderSLACollector) Collect(ch chan<- prometheus.Metric) {
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	count, oldest, err := c.stats.PendingOrderStats(ctx)
	if err != nil {
		slog.Error("failed to read the pending order SLA gauges", "error", err)
		ch <- prometheus.NewInvalidMetric(pendingDesc, err)
		ch <- prometheus.NewInvalidMetric(oldestDesc, err)
		return
	}
	age := 0.0
	if oldest != nil {
		if age = c.now().Sub(*oldest).Seconds(); age < 0 {
			age = 0
		}
	}
	ch <- prometheus.MustNewConstMetric(pendingDesc, prometheus.GaugeValue, float64(count))
	ch <- prometheus.MustNewConstMetric(oldestDesc, prometheus.GaugeValue, age)
}

// Handler serves /metrics: the Go runtime collectors and the pending order SLA gauges, on a
// registry of its own (nothing global, so a second service in one process does not clash).
func Handler(stats ports.OrderSLAStats) http.Handler {
	reg := prometheus.NewRegistry()
	reg.MustRegister(collectors.NewGoCollector(), NewOrderSLACollector(stats))
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
}
