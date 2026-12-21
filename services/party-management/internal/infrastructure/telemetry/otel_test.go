package telemetry

import (
	"context"
	"errors"
	"testing"
	"time"

	promclient "github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/prometheus"
)

func TestInitTracer_Success(t *testing.T) {
	// Call InitTracer with a dummy service name
	shutdown, err := InitTracer("test-party-service")
	assert.NoError(t, err)
	assert.NotNil(t, shutdown)

	// Since we are not doing a real exporter integration test that sends spans,
	// just verify it shuts down gracefully.
	ctx, cancel := context.WithTimeout(context.Background(), 1*time.Second)
	defer cancel()

	err = shutdown(ctx)
	assert.NoError(t, err)
}

type failingRegisterer struct{}

func (failingRegisterer) Register(promclient.Collector) error  { return errors.New("register boom") }
func (failingRegisterer) MustRegister(...promclient.Collector) {}
func (failingRegisterer) Unregister(promclient.Collector) bool { return false }

func TestInitTracer_ShutdownReportsContextError(t *testing.T) {
	shutdown, err := InitTracer("test-party-service-cancel")
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	assert.ErrorIs(t, shutdown(ctx), context.Canceled)
}

func TestInitTelemetry_TraceExporterError(t *testing.T) {
	shutdown, err := initTelemetry("svc",
		[]otlptracegrpc.Option{otlptracegrpc.WithServiceConfig("{bad")}, nil)

	assert.Nil(t, shutdown)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create trace exporter")
}

func TestInitTelemetry_MetricsExporterError(t *testing.T) {
	shutdown, err := initTelemetry("svc", nil,
		[]prometheus.Option{prometheus.WithRegisterer(failingRegisterer{})})

	assert.Nil(t, shutdown)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "failed to create prometheus exporter")
}
