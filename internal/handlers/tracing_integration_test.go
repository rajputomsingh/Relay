package handlers

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/delivery"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/security"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/rajputomsingh/relay/internal/tracing"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.opentelemetry.io/otel/codes"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

func TestDeliveryTraceAcrossMongoDB(t *testing.T) {
	_, db := connectTestDB(t, "relay_trace_"+bson.NewObjectID().Hex())
	events, endpoints := db.Collection("events"), db.Collection("endpoints")
	deliveries, attempts := db.Collection("deliveries"), db.Collection("delivery_attempts")
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()

	const parent = "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"
	const secret = "test-private-signing-secret-0123456789"
	var calls atomic.Int32
	hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || !bytes.Contains(body, []byte("private-payload")) || r.Header.Get(security.SignatureHeader) == "" {
			t.Error("expected the signed webhook")
		}
		for _, name := range []string{"traceparent", "tracestate", "baggage"} {
			if r.Header.Get(name) != "" || bytes.Contains(body, []byte(name)) {
				t.Error("trace metadata leaked into webhook")
			}
		}
		if calls.Add(1) <= 2 {
			w.Header().Set("Retry-After", "0")
			http.Error(w, "private-response", http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer hook.Close()
	epID := bson.NewObjectID()
	if _, err := endpoints.InsertOne(ctx, bson.M{
		"_id": epID, "tenant_id": testTenantID, "url": hook.URL + "/private-path",
		"enabled": true, "max_attempts": 2, "signing_secret": secret,
	}); err != nil {
		t.Fatal(err)
	}

	var exports atomic.Int32
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		data, err := io.ReadAll(r.Body)
		if err != nil || len(data) == 0 {
			t.Error("empty OTLP export")
		}
		for _, private := range []string{"private-", secret, testAPIKey, testTenantID, hook.URL, epID.Hex()} {
			if bytes.Contains(data, []byte(private)) {
				t.Error("private data in trace export")
			}
		}
		exports.Add(1)
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	defer collector.Close()
	provider, err := tracing.NewProvider(ctx, collector.URL, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := provider.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()
	recorder := tracetest.NewSpanRecorder()
	provider.RegisterSpanProcessor(recorder)
	ctx = tracing.WithProvider(ctx, provider)

	aggregator := lifecycle.NewAggregator(events, deliveries)
	fanout := delivery.NewFanout(events, endpoints, deliveries, aggregator, nil)
	mux := http.NewServeMux()
	NewEventsHandler(events, deliveries, fanout, aggregator).Register(mux)
	submit := func(path, body, incoming string) {
		t.Helper()
		req := httptest.NewRequestWithContext(tenant.WithTenant(ctx, testTenantID), http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+testAPIKey)
		req.Header.Set("Idempotency-Key", "private-key")
		req.Header.Set("traceparent", incoming)
		req.Header.Set("tracestate", "vendor=private-state")
		req.Header.Set("baggage", "name=private-baggage")
		res := httptest.NewRecorder()
		mux.ServeHTTP(res, req)
		if res.Code != http.StatusAccepted || strings.Contains(res.Body.String(), "traceparent") {
			t.Fatalf("expected 202 without trace metadata, got %d", res.Code)
		}
	}
	submit("/v1/events", `{"source":"private-source","event_type":"private-type","data":{"value":"private-payload"}}`, parent)
	var event bson.M
	if err := events.FindOne(ctx, bson.M{}).Decode(&event); err != nil {
		t.Fatal(err)
	}
	id := event["_id"].(bson.ObjectID)
	worker := delivery.NewWorker(events, endpoints, deliveries, attempts, aggregator, delivery.Config{
		PollInterval: 10 * time.Millisecond, RequestTimeout: 2 * time.Second, LeaseDuration: 30 * time.Second,
		Concurrency: 1, AllowPrivateWebhookURLs: true,
	})

	// Run outside the request context. Only MongoDB connects each step.
	runUntil := func(count int64) {
		t.Helper()
		workCtx, stop := context.WithCancel(ctx)
		done := make(chan struct{})
		go func() { defer close(done); worker.Run(workCtx) }()
		defer func() { stop(); <-done }()
		for {
			n, err := attempts.CountDocuments(ctx, bson.M{"event_id": id})
			if err != nil {
				t.Fatal(err)
			}
			if n >= count {
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}
	runUntil(2)
	submit("/v1/events/"+id.Hex()+"/replay", "", "")
	runUntil(3)
	if n, err := events.CountDocuments(ctx, bson.M{"_id": id, "delivery_status": lifecycle.StatusDelivered}); err != nil || n != 1 || calls.Load() != 3 {
		t.Fatalf("expected two failures then successful replay, calls=%d err=%v", calls.Load(), err)
	}
	if err := provider.ForceFlush(ctx); err != nil || exports.Load() == 0 {
		t.Fatalf("expected OTLP export, err=%v", err)
	}
	checkDeliveryTrace(t, ctx, recorder.Ended(), event)
}

func checkDeliveryTrace(t *testing.T, ctx context.Context, spans []sdktrace.ReadOnlySpan, event bson.M) {
	t.Helper()
	byName := map[string][]sdktrace.ReadOnlySpan{}
	for _, span := range spans {
		byName[span.Name()] = append(byName[span.Name()], span)
	}
	for name, count := range map[string]int{
		"POST /v1/events": 1, "event.persist": 1, "event.fanout": 1,
		"delivery.claim": 3, "delivery.attempt": 3, "POST webhook": 3, "POST /v1/events/{id}/replay": 1,
	} {
		if got := len(byName[name]); got != count {
			t.Fatalf("got %d %s spans, want %d", got, name, count)
		}
	}
	ingest := byName["POST /v1/events"][0]
	if ingest.Parent().SpanID().String() != "00f067aa0ba902b7" ||
		event["traceparent"] != tracing.Traceparent(trace.ContextWithSpanContext(ctx, ingest.SpanContext())) {
		t.Fatal("ingestion did not persist its own context")
	}
	replay := byName["POST /v1/events/{id}/replay"][0]
	if replay.Parent().IsValid() || replay.SpanContext().TraceID() == ingest.SpanContext().TraceID() ||
		len(replay.Links()) != 1 || !replay.Links()[0].SpanContext.Equal(ingest.SpanContext().WithRemote(true)) {
		t.Fatal("replay must start an independent trace linked to ingestion")
	}
	child := func(span, parent sdktrace.ReadOnlySpan) {
		t.Helper()
		if span.Parent().SpanID() != parent.SpanContext().SpanID() || span.SpanContext().TraceID() != parent.SpanContext().TraceID() {
			t.Errorf("%s is not a child of %s", span.Name(), parent.Name())
		}
	}
	fanout := byName["event.fanout"][0]
	child(byName["event.persist"][0], ingest)
	child(fanout, ingest)
	attempts := byName["delivery.attempt"]
	if events := attempts[0].Events(); len(events) != 1 || events[0].Name != "retry.scheduled" {
		t.Fatal("missing retry")
	}
	for i, parent := range []sdktrace.ReadOnlySpan{fanout, attempts[0], replay} {
		claim, call := byName["delivery.claim"][i], byName["POST webhook"][i]
		child(claim, parent)
		child(attempts[i], claim)
		child(call, attempts[i])
		if (call.Status().Code == codes.Error) != (i < 2) || (attempts[i].Status().Code == codes.Error) != (i < 2) {
			t.Errorf("wrong error status for attempt %d", i+1)
		}
	}
}
