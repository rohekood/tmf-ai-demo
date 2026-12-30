package metrics

import (
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"tmf/services/assurance/internal/core/ports"
)

// StatsTTL is the staleness bound of the gauges.
const StatsTTL = statsTTL

// HandlerAt serves the collector with a controlled clock.
func HandlerAt(stats ports.OrderSLAStats, now func() time.Time) http.Handler {
	c := NewOrderSLACollector(stats)
	c.now = now
	reg := prometheus.NewRegistry()
	reg.MustRegister(c)
	return promhttp.HandlerFor(reg, promhttp.HandlerOpts{})
}
