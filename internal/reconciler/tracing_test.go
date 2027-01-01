package reconciler

import (
	"context"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/delivery"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/rajputomsingh/relay/internal/tracing"
	"go.mongodb.org/mongo-driver/v2/bson"
	sdktrace "go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	"go.opentelemetry.io/otel/trace"
)

type traceFanout struct{ *delivery.Fanout }

func (f traceFanout) FanOutEvent(ctx context.Context, tid tenant.TenantID, id bson.ObjectID, source, eventType string) error {
	return f.CreateDeliveries(ctx, tid, id, source, eventType)
}

func TestRecoveryLinksWithoutReparenting(t *testing.T) {
	db := newReconcilerTestDB(t, "relay_recovery_trace_"+bson.NewObjectID().Hex())
	events, endpoints, deliveries := db.Collection("events"), db.Collection("endpoints"), db.Collection("deliveries")
	recorder := tracetest.NewSpanRecorder()
	ctx := tracing.WithProvider(t.Context(), sdktrace.NewTracerProvider(sdktrace.WithSpanProcessor(recorder)))
	original, span := tracing.Start(ctx, "original")
	parent := tracing.Traceparent(original)
	span.End()
	now := time.Now().UTC().Add(-10 * time.Minute)
	ep := bson.NewObjectID()
	if _, err := endpoints.InsertOne(ctx, bson.M{
		"_id": ep, "tenant_id": reconcilerTestTenant, "enabled": true, "max_attempts": 2,
	}); err != nil {
		t.Fatal(err)
	}
	for _, status := range []string{"", "incomplete", "completed"} {
		id := bson.NewObjectID()
		event := bson.M{
			"_id": id, "tenant_id": reconcilerTestTenant, "received_at": now, "source": "test",
			"event_type": "example", "delivery_status": "managed", "traceparent": parent,
		}
		if status != "" {
			event["fanout_status"] = status
		}
		if _, err := events.InsertOne(ctx, event); err != nil {
			t.Fatal(err)
		}
		if status != "" {
			if _, err := deliveries.InsertOne(ctx, bson.M{
				"event_id": id, "tenant_id": reconcilerTestTenant, "endpoint_id": ep,
				"status": "delivered", "traceparent": parent,
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	agg := lifecycle.NewAggregator(events, deliveries)
	fanout := traceFanout{delivery.NewFanout(events, endpoints, deliveries, agg, nil)}
	r := New(NewStore(db), fanout, agg, Config{OrphanThreshold: time.Minute}, newSilentLogger())
	r.reconcile(ctx)

	seen := map[string]int{}
	parents := map[trace.SpanID]bool{}
	for _, s := range recorder.Ended() {
		switch s.Name() {
		case "reconcile.orphan", "reconcile.incomplete", "reconcile.parent":
			seen[s.Name()]++
			if s.Parent().IsValid() || s.SpanContext().TraceID() == span.SpanContext().TraceID() ||
				len(s.Links()) != 1 || !s.Links()[0].SpanContext.Equal(span.SpanContext().WithRemote(true)) {
				t.Errorf("%s must link to the original trace", s.Name())
			}
		case "event.fanout":
			parents[s.SpanContext().SpanID()] = true
		}
	}
	if seen["reconcile.orphan"] != 1 || seen["reconcile.incomplete"] != 1 || seen["reconcile.parent"] != 1 {
		t.Fatalf("unexpected recovered events: %v", seen)
	}
	if n, err := deliveries.CountDocuments(ctx, bson.M{"traceparent": parent, "status": "delivered"}); err != nil || n != 2 {
		t.Fatal("recovery changed existing deliveries")
	}
	var created bson.M
	if err := deliveries.FindOne(ctx, bson.M{"status": "pending"}).Decode(&created); err != nil {
		t.Fatal(err)
	}
	saved, _ := created["traceparent"].(string)
	if !parents[trace.SpanContextFromContext(tracing.Resume(ctx, saved)).SpanID()] {
		t.Fatal("new delivery did not inherit recovery fan-out")
	}
}
