package delivery

import (
	"net/http"
	"net/http/httptest"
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
