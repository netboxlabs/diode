package telemetry

import (
	"fmt"
	"log/slog"
	"net/http"
	"time"

	"github.com/prometheus/client_golang/prometheus/promhttp"
)

// ServePrometheusMetricsIfNecessary serves the prometheus metrics if the metrics exporter is set to prometheus
func ServePrometheusMetricsIfNecessary(cfg Config, log *slog.Logger) {
	if cfg.MetricsExporter == "prometheus" {
		go ServePrometheusMetrics(cfg.MetricsPort, log)
	}
}

// newMetricsMux serves only /metrics. It must not be http.DefaultServeMux:
// net/http/pprof registers its handlers there, which would expose them on
// the metrics port.
func newMetricsMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.Handle("/metrics", promhttp.Handler())
	return mux
}

// ServePrometheusMetrics serves the prometheus metrics on the given port
func ServePrometheusMetrics(port int, log *slog.Logger) {
	server := &http.Server{
		Addr:              fmt.Sprintf(":%d", port),
		Handler:           newMetricsMux(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	if err := server.ListenAndServe(); err != nil {
		log.Error("failed to serve prometheus metrics", "error", err)
	}
}
