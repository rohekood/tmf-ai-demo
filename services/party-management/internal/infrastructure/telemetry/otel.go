package telemetry

import (
	"context"
	"fmt"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracegrpc"
	"go.opentelemetry.io/otel/exporters/prometheus"
	"go.opentelemetry.io/otel/propagation"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	semconv "go.opentelemetry.io/otel/semconv/v1.24.0"
)

// InitTracer initializes tracing and metrics, returning a shutdown function.
func InitTracer(serviceName string) (func(context.Context) error, error) {
	return initTelemetry(serviceName, nil, nil)
}

// initTelemetry wires tracing and metrics. The extra options let tests inject
// exporter configuration (including invalid ones) to exercise the error paths.
func initTelemetry(serviceName string, traceOpts []otlptracegrpc.Option, promOpts []prometheus.Option) (func(context.Context) error, error) {
	ctx := context.Background()

	res := resource.NewSchemaless(semconv.ServiceName(serviceName))

	// 1. Tracing
	stopTracing, err := initTracer(ctx, res, traceOpts...)
	if err != nil {
		return nil, err
	}

	// 2. Metrics
	stopMetrics, err := initMetrics(ctx, res, promOpts...)
	if err != nil {
		_ = stopTracing(ctx)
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

func initTracer(ctx context.Context, res *resource.Resource, opts ...otlptracegrpc.Option) (func(context.Context) error, error) {
	traceExporter, err := otlptracegrpc.New(ctx, append([]otlptracegrpc.Option{otlptracegrpc.WithInsecure()}, opts...)...)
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

func initMetrics(_ context.Context, res *resource.Resource, opts ...prometheus.Option) (func(context.Context) error, error) {
	exporter, err := prometheus.New(opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to create prometheus exporter: %w", err)
	}

	meterProvider := sdkmetric.NewMeterProvider(
		sdkmetric.WithResource(res),
		sdkmetric.WithReader(exporter),
	)
	otel.SetMeterProvider(meterProvider)

	return meterProvider.Shutdown, nil
}
