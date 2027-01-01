package delivery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/tracing"
	"go.mongodb.org/mongo-driver/v2/bson"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
)

func TestInactiveOrInvalidTracingDoesNotPreventDelivery(t *testing.T) {
	db := newWorkerIntegrationDB(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	ctx := t.Context()
	endpoint := insertWorkerIntegrationEndpoint(t, db.endpoints, server.URL, "", 1)
	worker := newIntegrationWorker(db, time.Second)
	recorder := tracetest.NewSpanRecorder()
	provider := sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder))

	for _, parent := range []any{nil, "invalid", 123} {
		event := insertWorkerIntegrationEvent(t, db.events)
		fanout := NewFanout(db.events, db.endpoints, db.deliveries, newTestAggregator(db), nil)
		if err := fanout.CreateDeliveries(ctx, workerIntegrationTenant, event, "example", "example"); err != nil {
			t.Fatal(err)
		}
		filter := bson.M{"event_id": event, "endpoint_id": endpoint}
		var row bson.M
		if err := db.deliveries.FindOne(ctx, filter).Decode(&row); err != nil {
			t.Fatal(err)
		}
		if _, exists := row["traceparent"]; exists {
			t.Fatal("tracing disabled but fan-out wrote a parent")
		}
		if parent != nil {
			if _, err := db.deliveries.UpdateOne(ctx, filter, bson.M{"$set": bson.M{"traceparent": parent}}); err != nil {
				t.Fatal(err)
			}
		}
		if err := worker.processOne(tracing.WithProvider(ctx, provider)); err != nil {
			t.Fatal(err)
		}
		if d := readWorkerDeliveryState(t, db.deliveries, row["_id"].(bson.ObjectID)); d.Status != StatusDelivered {
			t.Fatal("delivery did not complete")
		}
	}
	claims := 0
	for _, span := range recorder.Ended() {
		if span.Name() == "delivery.claim" && !span.Parent().IsValid() {
			claims++
		}
	}
	if claims != 3 {
		t.Fatalf("got %d independent claims, want 3", claims)
	}
}

func TestWorkerIntegrationDeliversWhenCollectorIsUnavailable(t *testing.T) {
	db := newWorkerIntegrationDB(t)
	rejected := make(chan struct{}, 1)
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/traces" {
			t.Errorf("unexpected export: %s %s", r.Method, r.URL.Path)
		}
		// The collector is down longer than the exporter's retry window.
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusServiceUnavailable)
		select {
		case rejected <- struct{}{}:
		default:
		}
	}))
	defer collector.Close()
	provider, err := tracing.NewProvider(t.Context(), collector.URL, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
		defer cancel()
		if err := provider.Shutdown(ctx); err != nil {
			t.Error(err)
		}
	}()

	var requests atomic.Int32
	webhook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			t.Errorf("webhook method = %s, want POST", r.Method)
		}
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer webhook.Close()
	endpoint := insertWorkerIntegrationEndpoint(t, db.endpoints, webhook.URL, "", 3)
	worker := newIntegrationWorker(db, time.Second)
	ctx, cancel := context.WithTimeout(tracing.WithProvider(t.Context(), provider), 10*time.Second)
	defer cancel()
	deliver := func() {
		t.Helper()
		event := insertWorkerIntegrationEvent(t, db.events)
		id := insertWorkerIntegrationDelivery(t, db.deliveries, event, endpoint, 3)
		if err := worker.processOne(ctx); err != nil {
			t.Fatal(err)
		}
		d := readWorkerDeliveryState(t, db.deliveries, id)
		if d.Status != StatusDelivered || d.DeliveredAt == nil || d.DeliveredAt.IsZero() {
			t.Fatalf("delivery %s: status = %q, delivered_at = %v", id.Hex(), d.Status, d.DeliveredAt)
		}
		if d.LeaseUntil != nil || d.LeaseToken != "" || d.NextAttemptAt != nil {
			t.Fatalf("delivery %s retained a lease or scheduled a retry", id.Hex())
		}
		attempts := readWorkerAttempts(t, db.attempts, event, endpoint)
		if len(attempts) != 1 || attempts[0].AttemptNumber != 1 ||
			attempts[0].Outcome != "delivered" || attempts[0].HTTPStatus != http.StatusNoContent {
			t.Fatalf("delivery %s: want one successful HTTP 204 attempt, got %+v", id.Hex(), attempts)
		}
	}

	deliver()
	// Wait for an actual failed export before processing the next event.
	select {
	case <-rejected:
	case <-ctx.Done():
		t.Fatal("collector never received a trace export")
	}
	deliver()
	if got := requests.Load(); got != 2 {
		t.Fatalf("webhook requests = %d, want 2", got)
	}
}
