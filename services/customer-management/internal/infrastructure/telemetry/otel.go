package telemetry

import (
	"context"
	"fmt"
	"log/slog"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
)

// Constructors for the pieces InitTracer wires together; tests replace them to exercise the
// failure paths that real exporters cannot be made to hit.
var (
	newResource     = resource.New
	newSpanExporter = func(ctx context.Context) (sdktrace.SpanExporter, error) {
		return otlptracegrpc.New(ctx, otlptracegrpc.WithInsecure())
	}
	newMetricReader = func() (sdkmetric.Reader, error) { return prometheus.New() }
)

// InitTracer initializes tracing and metrics, returning a shutdown function.
func InitTracer(serviceName string) (func(context.Context) error, error) {
	ctx := context.Background()

	res, err := newResource(ctx,
		resource.WithAttributes(
			semconv.ServiceName(serviceName),
		),
	)
	if err != nil {
		return nil, fmt.Errorf("failed to create resource: %w", err)
	}

	// 1. Tracing
	stopTracing, err := initTracer(ctx, res)
	if err != nil {
		return nil, err
	}

	// 2. Metrics
	stopMetrics, err := initMetrics(ctx, res)
	if err != nil {
		if traceErr := stopTracing(ctx); traceErr != nil {
			// standard logger if slog not valid, but we will add slog
			slog.Error("failed to stop tracing during cleanup", "error", traceErr)
		}
		return nil, err
	}

	return func(ctx context.Context) error {
		err1 := stopTracing(ctx)
		err2 := stopMetrics(ctx)
		if err1 != nil {
			return err1
		}
		return err2
	}, nil
}

func initTracer(ctx context.Context, res *resource.Resource) (func(context.Context) error, error) {
	traceExporter, err := newSpanExporter(ctx)
	if err != nil {
		return nil, fmt.Errorf("failed to create trace exporter: %w", err)
	}

	bsp := sdktrace.NewBatchSpanProcessor(traceExporter)
	tracerProvider := sdktrace.NewTracerProvider(
		sdktrace.WithSampler(sdktrace.AlwaysSample()),
		sdktrace.WithResource(res),
		sdktrace.WithSpanProcessor(bsp),
	)
	otel.SetTracerProvider(tracerProvider)

	otel.SetTextMapPropagator(propagation.NewCompositeTextMapPropagator(propagation.TraceContext{}, propagation.Baggage{}))

	return tracerProvider.Shutdown, nil
}

func initMetrics(ctx context.Context, res *resource.Resource) (func(context.Context) error, error) {
	reader, err := newMetricReader()
	if err != nil {
		return nil, fmt.Errorf("failed to create prometheus exporter: %w", err)
	}

	meterProvider := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(reader),
	)
	otel.SetMeterProvider(meterProvider)

	return meterProvider.Shutdown, nil
}
