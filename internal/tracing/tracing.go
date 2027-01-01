// Package tracing keeps Relay's tracer local to the server and its workers.
// Nothing is installed in OpenTelemetry's global provider or propagator.
package tracing

import (
	"context"
	"strings"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/exporters/otlp/otlptrace/otlptracehttp"
	"go.opentelemetry.io/otel/propagation"
	"go.opentelemetry.io/otel/sdk/resource"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/trace"
	"go.opentelemetry.io/otel/trace/noop"
)

func NewProvider(ctx context.Context, endpoint string, rate float64) (*sdktrace.TracerProvider, error) {
	res, err := resource.New(ctx,
		resource.WithAttributes(attribute.String("service.name", "relay")),
		resource.WithTelemetrySDK(),
		resource.WithFromEnv(),
	)
	if err != nil {
		return nil, err
	}
	exporter, err := otlptracehttp.New(ctx,
		otlptracehttp.WithEndpointURL(strings.TrimRight(endpoint, "/")+"/v1/traces"),
		otlptracehttp.WithTimeout(3*time.Second),
	)
	if err != nil {
		return nil, err
	}

	// The batch processor drops spans on overflow. Never use WithBlocking
	// here: neither delivery nor lease renewal can wait for a collector.
	return sdktrace.NewTracerProvider(
		sdktrace.WithResource(res),
		sdktrace.WithSampler(sdktrace.ParentBased(sdktrace.TraceIDRatioBased(rate))),
		sdktrace.WithBatcher(exporter,
			sdktrace.WithMaxQueueSize(2048),
			sdktrace.WithMaxExportBatchSize(512),
			sdktrace.WithBatchTimeout(time.Second),
			sdktrace.WithExportTimeout(3*time.Second),
		),
	), nil
}

type tracerKey struct{}

func WithProvider(ctx context.Context, provider trace.TracerProvider) context.Context {
	return context.WithValue(ctx, tracerKey{}, provider.Tracer("github.com/rajputomsingh/relay"))
}

func Enabled(ctx context.Context) bool {
	return ctx.Value(tracerKey{}) != nil
}

func Start(ctx context.Context, name string, opts ...trace.SpanStartOption) (context.Context, trace.Span) {
	tracer, ok := ctx.Value(tracerKey{}).(trace.Tracer)
	if !ok {
		return ctx, noop.Span{}
	}
	return tracer.Start(ctx, name, opts...)
}

// End omits error messages. Driver and transport errors can contain
// customer data, URLs or credentials.
func End(span trace.Span, failed bool) {
	if failed {
		span.SetStatus(codes.Error, "")
	}
	span.End()
}

// Traceparent is the only propagation field written to MongoDB. Keep
// unsampled parents too so later workers respect the sampling decision.
func Traceparent(ctx context.Context) string {
	if !Enabled(ctx) {
		return ""
	}
	carrier := propagation.MapCarrier{}
	propagation.TraceContext{}.Inject(ctx, carrier)
	return carrier.Get("traceparent")
}

func Resume(ctx context.Context, parent string) context.Context {
	if parent == "" || !Enabled(ctx) {
		return ctx
	}
	return propagation.TraceContext{}.Extract(ctx, propagation.MapCarrier{"traceparent": parent})
}

// Link relates independent work to an earlier event without inheriting
// its lifetime or sampling decision.
func Link(ctx context.Context, parent string) {
	span := trace.SpanFromContext(ctx)
	if !span.IsRecording() || parent == "" || !Enabled(ctx) {
		return
	}
	origin := propagation.TraceContext{}.Extract(context.Background(), propagation.MapCarrier{"traceparent": parent})
	if sc := trace.SpanContextFromContext(origin); sc.IsValid() {
		span.AddLink(trace.Link{SpanContext: sc})
	}
}
