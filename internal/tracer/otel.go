package tracer

import (
	"context"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
)

const tracerName = "tilt.dev/usage"

// InitOpenTelemetry creates a tracer that sends spans to the exporter.
// The tracer stops when ctx is done.
func InitOpenTelemetry(ctx context.Context, exporter sdktrace.SpanExporter) trace.Tracer {
	tp := sdktrace.NewTracerProvider(sdktrace.WithSampler(sdktrace.AlwaysSample()))
	sp := sdktrace.NewBatchSpanProcessor(exporter)
	tp.RegisterSpanProcessor(sp)
	context.AfterFunc(ctx, func() {
		_ = tp.Shutdown(context.Background())
	})
	return tp.Tracer(tracerName)
}
