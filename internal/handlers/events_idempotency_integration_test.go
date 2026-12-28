package handlers

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

type countingEventFanout struct{ calls atomic.Int64 }

func (f *countingEventFanout) CreateDeliveries(_ context.Context, _ tenant.TenantID, _ bson.ObjectID, _, _ string) error {
	f.calls.Add(1)
	return nil
}

func newIdempotencyTestHandler(t *testing.T) (*EventsHandler, *mongo.Collection, *countingEventFanout) {
	t.Helper()
	db, _ := newMongoInspectionIntegration(t)
	collection := db.Collection("events")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys:    bson.D{{Key: "tenant_id", Value: 1}, {Key: "idempotency_key", Value: 1}},
		Options: options.Index().SetUnique(true),
	})
	if err != nil {
		t.Fatalf("create idempotency index: %v", err)
	}
	fanout := &countingEventFanout{}
	return NewEventsHandler(collection, nil, fanout, nil), collection, fanout
}

func submitIdempotencyEvent(h *EventsHandler, tenantID, key, payload string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "/v1/events", strings.NewReader(payload))
	req.Header.Set("Idempotency-Key", key)
	req = req.WithContext(tenant.WithTenant(req.Context(), tenant.TenantID(tenantID)))
	result := httptest.NewRecorder()
	h.create(result, req)
	return result
}

func eventResponseID(t *testing.T, response *httptest.ResponseRecorder, status int) string {
	t.Helper()
	if response.Code != status {
		t.Fatalf("expected %d, got %d: %s", status, response.Code, response.Body.String())
	}
	var body struct {
		EventID string `json:"event_id"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || body.EventID == "" {
		t.Fatalf("invalid event response: %s (%v)", response.Body.String(), err)
	}
	return body.EventID
}

func TestEventIdempotencyPayloadIntegration(t *testing.T) {
	h, collection, fanout := newIdempotencyTestHandler(t)
	const original = `{"source":"orders","event_type":"paid","data":{"nested":{"a":1,"b":[true,null]}}}`
	const reordered = `{"data":{"nested":{"b":[true,null],"a":1.0}},"event_type":" paid ","source":" orders "}`
	id := eventResponseID(t, submitIdempotencyEvent(h, "tenant-a", "key", original), http.StatusAccepted)
	if retryID := eventResponseID(t, submitIdempotencyEvent(h, "tenant-a", "key", reordered), http.StatusOK); retryID != id {
		t.Fatalf("retry returned %q, want %q", retryID, id)
	}
	for _, payload := range []string{
		`{"source":"other","event_type":"paid","data":{"nested":{"a":1,"b":[true,null]}}}`,
		`{"source":"orders","event_type":"other","data":{"nested":{"a":1,"b":[true,null]}}}`,
		`{"source":"orders","event_type":"paid","data":{"nested":{"a":2,"b":[true,null]}}}`,
	} {
		response := submitIdempotencyEvent(h, "tenant-a", "key", payload)
		if response.Code != http.StatusConflict {
			t.Errorf("expected conflict, got %d: %s", response.Code, response.Body.String())
		}
	}
	otherID := eventResponseID(t, submitIdempotencyEvent(h, "tenant-b", "key", original), http.StatusAccepted)
	if otherID == id || fanout.calls.Load() != 2 {
		t.Fatalf("tenant isolation or fanout failed: IDs %q %q, calls %d", id, otherID, fanout.calls.Load())
	}
	count, err := collection.CountDocuments(context.Background(), bson.M{})
	if err != nil || count != 2 {
		t.Fatalf("expected two stored events, got %d: %v", count, err)
	}
}

func TestEventIdempotencyConcurrentIntegration(t *testing.T) {
	h, collection, fanout := newIdempotencyTestHandler(t)
	const payload = `{"source":"orders","event_type":"paid","data":{"amount":10}}`
	const workers = 16
	responses := make([]*httptest.ResponseRecorder, workers)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range responses {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			responses[i] = submitIdempotencyEvent(h, "tenant-a", "key", payload)
		}(i)
	}
	close(start)
	wg.Wait()
	var id string
	accepted := 0
	for _, response := range responses {
		status := response.Code
		if status == http.StatusAccepted {
			accepted++
		} else if status != http.StatusOK {
			t.Fatalf("unexpected response %d: %s", status, response.Body.String())
		}
		current := eventResponseID(t, response, status)
		if id != "" && current != id {
			t.Fatalf("different event IDs: %q and %q", id, current)
		}
		id = current
	}
	count, err := collection.CountDocuments(context.Background(), bson.M{})
	if err != nil || count != 1 || accepted != 1 || fanout.calls.Load() != 1 {
		t.Fatalf("expected one event and fanout, got count=%d accepted=%d fanout=%d err=%v", count, accepted, fanout.calls.Load(), err)
	}
}

func TestEventIdempotencyUnrelatedDuplicateIntegration(t *testing.T) {
	h, collection, _ := newIdempotencyTestHandler(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_, err := collection.Indexes().CreateOne(ctx, mongo.IndexModel{
		Keys: bson.D{{Key: "source", Value: 1}}, Options: options.Index().SetUnique(true),
	})
	if err != nil {
		t.Fatalf("create unrelated unique index: %v", err)
	}
	const payload = `{"source":"orders","event_type":"paid","data":{}}`
	eventResponseID(t, submitIdempotencyEvent(h, "tenant-a", "first", payload), http.StatusAccepted)
	response := submitIdempotencyEvent(h, "tenant-b", "second", payload)
	if response.Code != http.StatusInternalServerError {
		t.Fatalf("expected lookup failure 500, got %d: %s", response.Code, response.Body.String())
	}
}
