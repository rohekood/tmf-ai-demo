package telemetry

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
)

var errBoom = errors.New("boom")

type fakeExporter struct{ shutdownErr error }

func (f fakeExporter) ExportSpans(context.Context, []sdktrace.ReadOnlySpan) error { return nil }
func (f fakeExporter) Shutdown(context.Context) error                             { return f.shutdownErr }

type fakeReader struct {
	*sdkmetric.ManualReader
	shutdownErr error
}

func (f fakeReader) Shutdown(ctx context.Context) error {
	_ = f.ManualReader.Shutdown(ctx)
	return f.shutdownErr
}

// stub replaces the constructors for the duration of one test.
func stub(t *testing.T, exp func() (sdktrace.SpanExporter, error), reader func() (sdkmetric.Reader, error)) {
	t.Helper()
	oldRes, oldExp, oldReader := newResource, newSpanExporter, newMetricReader
	t.Cleanup(func() { newResource, newSpanExporter, newMetricReader = oldRes, oldExp, oldReader })
	if exp != nil {
		newSpanExporter = func(context.Context) (sdktrace.SpanExporter, error) { return exp() }
	}
	if reader != nil {
		newMetricReader = reader
	}
}

func okExporter(err error) func() (sdktrace.SpanExporter, error) {
	return func() (sdktrace.SpanExporter, error) { return fakeExporter{shutdownErr: err}, nil }
}

func okReader(err error) func() (sdkmetric.Reader, error) {
	return func() (sdkmetric.Reader, error) {
		return fakeReader{ManualReader: sdkmetric.NewManualReader(), shutdownErr: err}, nil
	}
}

func TestInitTracer_ResourceError(t *testing.T) {
	stub(t, nil, nil)
	newResource = func(context.Context, ...resource.Option) (*resource.Resource, error) { return nil, errBoom }

	shutdown, err := InitTracer("svc")

	require.ErrorIs(t, err, errBoom)
	assert.Nil(t, shutdown)
	assert.Contains(t, err.Error(), "failed to create resource")
}

func TestInitTracer_TraceExporterError(t *testing.T) {
	stub(t, func() (sdktrace.SpanExporter, error) { return nil, errBoom }, nil)

	shutdown, err := InitTracer("svc")

	require.ErrorIs(t, err, errBoom)
	assert.Nil(t, shutdown)
	assert.Contains(t, err.Error(), "failed to create trace exporter")
}

func TestInitTracer_MetricsErrorStopsTracing(t *testing.T) {
	for name, stopErr := range map[string]error{"clean tracing shutdown": nil, "tracing shutdown also fails": errBoom} {
		t.Run(name, func(t *testing.T) {
			stub(t, okExporter(stopErr), func() (sdkmetric.Reader, error) { return nil, errors.New("no metrics") })

			shutdown, err := InitTracer("svc")

			require.Error(t, err)
			assert.Contains(t, err.Error(), "failed to create prometheus exporter")
			assert.Nil(t, shutdown)
		})
	}
}

func TestInitTracer_ShutdownReportsFirstError(t *testing.T) {
	traceErr, metricErr := errors.New("trace shutdown"), errors.New("metric shutdown")
	cases := []struct {
		name         string
		trace, meter error
		want         error
	}{
		{"both fine", nil, nil, nil},
		{"tracing fails", traceErr, nil, traceErr},
		{"metrics fails", nil, metricErr, metricErr},
		{"both fail reports tracing", traceErr, metricErr, traceErr},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			stub(t, okExporter(tc.trace), okReader(tc.meter))
			shutdown, err := InitTracer("svc")
			require.NoError(t, err)

			got := shutdown(context.Background())
			if tc.want == nil {
				assert.NoError(t, got)
			} else {
				assert.ErrorIs(t, got, tc.want)
			}
		})
	}
}
