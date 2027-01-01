package tracing

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
	collector "go.opentelemetry.io/proto/otlp/collector/trace/v1"
	"google.golang.org/protobuf/proto"
)

func TestPropagation(t *testing.T) {
	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	off, span := Start(Resume(t.Context(), parent), "disabled")
	End(span, true)
	if Enabled(off) || Traceparent(off) != "" || trace.SpanContextFromContext(off).IsValid() {
		t.Fatal("disabled tracer accepted a parent")
	}

	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))
	base := WithProvider(t.Context(), provider)
	ctx, first := Start(Resume(base, parent), "first")
	saved := Traceparent(ctx)
	End(first, false)
	_, next := Start(Resume(base, saved), "second")
	End(next, true)

	other, independent := Start(Resume(base, "invalid"), "independent")
	Link(other, "invalid")
	Link(other, saved)
	End(independent, false)

	spans := recorder.Ended()
	if len(spans) != 3 || !spans[0].Parent().IsRemote() || Traceparent(Resume(base, parent)) != parent {
		t.Fatal("did not preserve the incoming W3C parent")
	}
	if !spans[1].Parent().Equal(first.SpanContext().WithRemote(true)) || spans[1].Status().Description != "" {
		t.Fatal("continuation lost its parent or included an error description")
	}
	if spans[2].Parent().IsValid() || len(spans[2].Links()) != 1 ||
		!spans[2].Links()[0].SpanContext.Equal(first.SpanContext().WithRemote(true)) {
		t.Fatal("expected only a link to the first span")
	}
}

func TestSamplingSurvivesHandoff(t *testing.T) {
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(collector.Close)
	withRate := func(rate float64) context.Context {
		t.Helper()
		provider, err := NewProvider(t.Context(), collector.URL, rate)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := provider.Shutdown(ctx); err != nil {
				t.Error(err)
			}
		})
		return WithProvider(t.Context(), provider)
	}

	const traceID = "4bf92f3577b34da6a3ce929d0e0e4736"
	const remote = "00-" + traceID + "-00f067aa0ba902b7-"
	zero, one := withRate(0), withRate(1)
	for _, tc := range []struct {
		name, parent string
		api, worker  context.Context
		sampled      bool
	}{
		{"sampled parent at zero", remote + "01", zero, zero, true},
		{"unsampled parent at one", remote + "00", one, one, false},
		{"no parent at zero", "", zero, one, false},
		{"invalid parent at one", "invalid", one, zero, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(tc.api, http.MethodPost, "/v1/events", nil)
			if tc.parent != "" {
				req.Header.Set("traceparent", tc.parent)
			}
			var saved string
			var id trace.TraceID
			Handler("/v1/events", func(_ http.ResponseWriter, r *http.Request) {
				span := trace.SpanFromContext(r.Context())
				id = span.SpanContext().TraceID()
				saved = Traceparent(r.Context())
				if span.IsRecording() != tc.sampled || span.SpanContext().IsSampled() != tc.sampled {
					t.Errorf("server sampling = %t, want %t", span.SpanContext().IsSampled(), tc.sampled)
				}
			}).ServeHTTP(httptest.NewRecorder(), req)
			if !id.IsValid() || saved == "" || (strings.HasPrefix(tc.parent, remote) && id.String() != traceID) {
				t.Fatalf("unexpected saved traceparent %q", saved)
			}

			_, claim := Start(Resume(tc.worker, saved), "delivery.claim")
			defer claim.End()
			if claim.SpanContext().TraceID() != id || claim.IsRecording() != tc.sampled ||
				claim.SpanContext().IsSampled() != tc.sampled {
				t.Fatalf("worker changed trace or sampling decision for %q", saved)
			}
		})
	}
}

func TestOTLPExport(t *testing.T) {
	t.Setenv("OTEL_SERVICE_NAME", "relay-test")
	t.Setenv("OTEL_RESOURCE_ATTRIBUTES", "deployment.environment.name=local")
	var batch collector.ExportTraceServiceRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/prefix/v1/traces" || r.Header.Get("Content-Type") != "application/x-protobuf" {
			t.Error("expected OTLP/HTTP protobuf POST at the configured prefix")
		}
		data, err := io.ReadAll(r.Body)
		if err != nil || proto.Unmarshal(data, &batch) != nil {
			t.Error("invalid OTLP request")
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	provider, err := NewProvider(t.Context(), server.URL+"/prefix/", 1)
	if err != nil {
		server.Close()
		t.Fatal(err)
	}
	_, span := Start(WithProvider(t.Context(), provider), "test")
	End(span, false)
	err = provider.Shutdown(t.Context())
	server.Close()
	if err != nil {
		t.Fatal(err)
	}
	if len(batch.ResourceSpans) != 1 {
		t.Fatal("missing exported resource")
	}
	rs := batch.ResourceSpans[0]
	attrs := map[string]string{}
	for _, attr := range rs.Resource.Attributes {
		attrs[attr.Key] = attr.Value.GetStringValue()
	}
	if attrs["service.name"] != "relay-test" || attrs["deployment.environment.name"] != "local" {
		t.Fatal("missing configured resource attributes")
	}
	if len(rs.ScopeSpans) != 1 || len(rs.ScopeSpans[0].Spans) != 1 || rs.ScopeSpans[0].Spans[0].Name != "test" {
		t.Fatal("missing exported span")
	}
}

func TestStalledCollectorDoesNotBlock(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		first.Do(func() { close(started) })
		<-release
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	provider, err := NewProvider(t.Context(), server.URL, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		close(release)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := provider.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	ctx := WithProvider(t.Context(), provider)
	produce := func(n int) {
		for range n {
			_, span := Start(ctx, "work")
			End(span, false)
		}
	}
	produce(512)
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("collector was never contacted")
	}
	done := make(chan struct{})
	go func() {
		produce(4096) // Twice the full queue while export cannot make progress.
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("full trace queue blocked the producer")
	}
}
