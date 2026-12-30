// Package metrics exposes Assurance's Prometheus gauges.
package metrics

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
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

// statsTTL bounds how stale a gauge can be: /metrics is open on the API port, so the stats query
// (count and min over order_slas) runs at most once per statsTTL however many scrapes arrive.
const statsTTL = 5 * time.Second

// OrderSLACollector reads the gauges of the pending order SLA rows at scrape time, so a dead
// monitor cannot leave a stale zero. The read is shared: scrapes inside statsTTL of the last one
// reuse its result (a failure too, so a down database is not queried per request), and scrapes
// that arrive together wait for the one query in flight. A failed read emits an invalid metric
// (the scrape reports the error) instead of a made-up value.
type OrderSLACollector struct {
	stats   ports.OrderSLAStats
	now     func() time.Time
	timeout time.Duration
	ttl     time.Duration

	mu     sync.Mutex
	readAt time.Time
	count  int64
	oldest *time.Time
	err    error
}

// read returns the stats, running the query only when the last result is older than the ttl.
func (c *OrderSLACollector) read() (int64, *time.Time, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.now().Sub(c.readAt) < c.ttl {
		return c.count, c.oldest, c.err
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.timeout)
	defer cancel()
	c.count, c.oldest, c.err = c.stats.PendingOrderStats(ctx)
	c.readAt = c.now()
	return c.count, c.oldest, c.err
}

var _ prometheus.Collector = (*OrderSLACollector)(nil)

// NewOrderSLACollector returns the collector over stats.
func NewOrderSLACollector(stats ports.OrderSLAStats) *OrderSLACollector {
	return &OrderSLACollector{stats: stats, now: time.Now, timeout: 5 * time.Second, ttl: statsTTL}
}

// Describe implements prometheus.Collector.
func (c *OrderSLACollector) Describe(ch chan<- *prometheus.Desc) {
	ch <- pendingDesc
	ch <- oldestDesc
}

// Collect implements prometheus.Collector.
func (c *OrderSLACollector) Collect(ch chan<- prometheus.Metric) {
	count, oldest, err := c.read()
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
