package main

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/event"
)

func TestLocalURI(t *testing.T) {
	for _, binding := range []string{"0.0.0.0:123", "localhost:27017", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1:33/?foo", "127.0.0.1:1\n127.0.0.1:2"} {
		if _, err := localURI(binding); err == nil {
			t.Errorf("accepted %q", binding)
		}
	}
	uri, err := localURI("127.0.0.1:49000")
	if err != nil || uri != "mongodb://127.0.0.1:49000/?directConnection=true" {
		t.Fatalf("%q: %v", uri, err)
	}
}

func TestLimits(t *testing.T) {
	good := config{Mode: "mixed", Rate: 100, Seconds: 4, Workers: 4, Ingesters: 8, MaxPool: 8, Repeat: 1, Backlog: -1}
	if err := good.validate(); err != nil {
		t.Fatal(err)
	}
	for _, change := range []func(*config){
		func(c *config) { c.MinPool = 9 }, func(c *config) { c.MaxPool = 0 }, func(c *config) { c.Ingesters = 0 },
		func(c *config) { c.Mode = "unknown" }, func(c *config) { c.Workers = 33 }, func(c *config) { c.Seconds = 0 },
		func(c *config) { c.Rate = 0 }, func(c *config) { c.Backlog = -2 }, func(c *config) { c.Repeat = 0 },
	} {
		bad := good
		change(&bad)
		if bad.validate() == nil {
			t.Errorf("accepted %+v", bad)
		}
	}
}

func TestQuantilesAndRates(t *testing.T) {
	if quantiles(nil) != nil {
		t.Fatal("missing samples should be null")
	}
	var samples []time.Duration
	for i := 100; i > 0; i-- {
		samples = append(samples, time.Duration(i)*time.Millisecond)
	}
	s := metrics{Started: 125, Success: 100, Errors: 20, Timeouts: 5, Late: 5}
	s.finish(2, samples)
	if s.SuccessPerSec != 50 || s.ErrorPct != 16 || s.TimeoutPct != 4 || *s.LatencyMS != (percentiles{50, 95, 99}) {
		t.Fatalf("bad summary: %+v", s)
	}
}

func raw(t *testing.T, v bson.M) bson.Raw {
	t.Helper()
	b, err := bson.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestClaimRequiresMatchingAcknowledgement(t *testing.T) {
	var m monitor
	now := time.Now()
	m.begin(now, now.Add(time.Minute))
	cb := m.commands()
	ctx := t.Context()
	for i := int64(1); i <= 3; i++ {
		id := bson.NewObjectID()
		cb.Started(ctx, &event.CommandStartedEvent{CommandName: "findAndModify"})
		cb.Succeeded(ctx, &event.CommandSucceededEvent{
			CommandFinishedEvent: event.CommandFinishedEvent{CommandName: "findAndModify", Duration: time.Millisecond},
			Reply:                raw(t, bson.M{"value": bson.M{"_id": id, "created_at": now}}),
		})
		// An unrelated fan-out update must not consume the claim.
		for _, status := range []string{"pending", "delivered"} {
			cb.Started(ctx, &event.CommandStartedEvent{CommandName: "update", RequestID: i,
				Command: raw(t, bson.M{"updates": bson.A{bson.M{"q": bson.M{"_id": id}, "u": bson.M{"$set": bson.M{"status": status}}}}})})
		}
	}
	cb.Failed(ctx, &event.CommandFailedEvent{CommandFinishedEvent: event.CommandFinishedEvent{RequestID: 3}, Failure: context.DeadlineExceeded})
	for _, i := range []int64{3, 2, 1, 1} {
		cb.Succeeded(ctx, &event.CommandSucceededEvent{
			CommandFinishedEvent: event.CommandFinishedEvent{CommandName: "update", RequestID: i},
			Reply:                raw(t, bson.M{"n": i % 2}),
		})
	}
	if m.delivery.Started != 3 || m.delivery.Success != 1 || len(m.service) != 1 || m.service[0] < time.Millisecond || m.pool.CommandTimeouts != 1 {
		t.Fatalf("bad accounting: %+v %+v", m.delivery, m.pool)
	}
}

func TestPoolIntegral(t *testing.T) {
	var m monitor
	start := time.Now()
	m.begin(start, start.Add(2*time.Second))
	m.active = 2
	m.integrate(start.Add(time.Second))
	m.active = 0
	r := report{Config: config{MaxPool: 4, Mode: "ingestion-only"}}
	m.summarize(&r)
	if r.Pool.AvgUtilPct != 25 || r.Delivery != nil {
		t.Fatalf("unexpected summary %+v", r)
	}
}

func TestIngest(t *testing.T) {
	h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id, ok := tenant.FromContext(r.Context())
		if !ok || id != tid || r.URL.Path != "/v1/events" || r.Method != "POST" {
			t.Error("bad request")
		}
		if r.Header.Get("Idempotency-Key") == "live-0" {
			w.WriteHeader(http.StatusAccepted)
			return
		}
		w.WriteHeader(http.StatusInternalServerError)
	})
	// All arrivals are due now. Use a wide cutoff to avoid timer-sensitive assertions.
	now := time.Now()
	c := config{Rate: 10, Seconds: 1, Ingesters: 10}
	s := ingest(t.Context(), h, c, now.Add(-time.Second), now.Add(time.Minute))
	if s.Success != 1 || s.Errors != 9 || s.ErrorPct != 90 || s.Skipped != 0 {
		t.Fatalf("%+v", s)
	}
	past := ingest(t.Context(), h, c, now.Add(-time.Second), now)
	if past.Skipped != 10 || past.Started != 0 || past.LatencyMS != nil {
		t.Fatalf("%+v", past)
	}
}
