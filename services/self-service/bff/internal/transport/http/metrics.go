package http

import (
	"fmt"
	"net/http"
	"strings"
)

// RegisterMetricsRoute registers GET /metrics, the Prometheus text exposition of
// the rate limiter's rejection counters: bff_rate_limit_rejected_total{scope}
// (every scope is printed, zero until it rejects) and bff_rate_limit_enabled.
// rl may be nil (limiting off): the counters are then all 0 and enabled is 0.
//
// The route is outside /api, so it is neither authenticated nor limited. The
// self-service nginx proxies only /api/ and /ws/, so the ingress never reaches it;
// it is for the in-cluster scraper (restrict it with the chart's networkPolicy).
func RegisterMetricsRoute(mux *http.ServeMux, rl *RateLimiter) {
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, _ *http.Request) {
		var b strings.Builder
		b.WriteString("# HELP bff_rate_limit_enabled 1 when request rate limiting is on.\n")
		b.WriteString("# TYPE bff_rate_limit_enabled gauge\n")
		enabled := 0
		if rl != nil {
			enabled = 1
		}
		fmt.Fprintf(&b, "bff_rate_limit_enabled %d\n", enabled)
		b.WriteString("# HELP bff_rate_limit_rejected_total Requests rejected with 429 (or websocket closes), by limiter scope, since start.\n")
		b.WriteString("# TYPE bff_rate_limit_rejected_total counter\n")
		for _, s := range allScopes {
			fmt.Fprintf(&b, "bff_rate_limit_rejected_total{scope=%q} %d\n", s, rl.Rejected(s))
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(b.String()))
	})
}
