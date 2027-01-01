package main

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rajputomsingh/relay/internal/database"
	"github.com/rajputomsingh/relay/internal/delivery"
	"github.com/rajputomsingh/relay/internal/endpoints"
	"github.com/rajputomsingh/relay/internal/handlers"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const tid = "relay-benchmark"

func seed(ctx context.Context, db *mongo.Database, url string, count int) error {
	if err := database.EnsureMultiEndpointIndexes(ctx, db); err != nil {
		return err
	}
	now := time.Now().UTC()
	ep := endpoints.Endpoint{ID: bson.NewObjectID(), Name: "sink", TenantID: tid, URL: url, Enabled: true, MaxAttempts: 8, CreatedAt: now, UpdatedAt: now}
	if _, err := db.Collection("endpoints").InsertOne(ctx, ep); err != nil {
		return err
	}
	for offset := 0; offset < count; offset += 500 {
		var events, rows []any
		for i := offset; i < min(offset+500, count); i++ {
			id := bson.NewObjectID()
			events = append(events, bson.M{"_id": id, "tenant_id": tid, "idempotency_key": "seed-" + strconv.Itoa(i),
				"source": "bench", "event_type": "bench.delivery", "data": bson.M{"n": i}, "received_at": now,
				"status": "accepted", "delivery_status": "pending", "delivery_attempts": 0, "fanout_status": "completed", "fanout_expected_count": 1, "fanout_completed_at": now})
			rows = append(rows, delivery.Delivery{ID: bson.NewObjectID(), EventID: id, EndpointID: ep.ID, TenantID: tid,
				Status: delivery.StatusPending, MaxAttempts: ep.MaxAttempts, CreatedAt: now, UpdatedAt: now})
		}
		if _, err := db.Collection("events").InsertMany(ctx, events); err != nil {
			return err
		}
		if _, err := db.Collection("deliveries").InsertMany(ctx, rows); err != nil {
			return err
		}
	}
	return nil
}

func measure(ctx context.Context, db *mongo.Database, id string, m *monitor, r *report) error {
	c := r.Config
	sink := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }))
	defer sink.Close()
	if err := seed(ctx, db, sink.URL, c.Backlog); err != nil {
		return err
	}
	events, eps, rows := db.Collection("events"), db.Collection("endpoints"), db.Collection("deliveries")
	attempts := db.Collection("delivery_attempts")
	agg := lifecycle.NewAggregator(events, rows)
	logger := slog.New(slog.DiscardHandler)
	mux := http.NewServeMux()
	fanout := delivery.NewFanout(events, eps, rows, agg, logger)
	handlers.NewEventsHandler(events, rows, fanout, agg).Register(mux)
	worker := delivery.NewWorker(events, eps, rows, attempts, agg, delivery.Config{
		Concurrency: c.Workers, PollInterval: time.Second * time.Duration(c.Workers) / time.Duration(c.Rate),
		RequestTimeout: 10 * time.Second, LeaseDuration: 30 * time.Second, AllowPrivateWebhookURLs: true, Logger: logger,
	})
	var metricsHandler *handlers.MetricsHandler
	if c.Scrapes > 0 {
		metricsHandler = handlers.NewMetricsHandler(events, attempts, rows).WithWorkerHealth(worker)
		metricsHandler.Register(mux)
	}
	before := sample(id)
	initial := snapshot(ctx, db)
	start := time.Now()
	end := start.Add(time.Duration(c.Seconds) * time.Second)
	r.Start = start.UTC()
	m.begin(start, end)
	var wg sync.WaitGroup
	workerCtx, cancel := context.WithCancel(ctx)
	if c.Mode != "ingestion-only" {
		wg.Go(func() { worker.Run(workerCtx) })
	}
	var refreshCommands atomic.Int64
	if metricsHandler != nil {
		wg.Go(func() {
			refreshCtx := context.WithValue(workerCtx, metricsCommandKey{}, &refreshCommands)
			metricsHandler.Run(refreshCtx, time.Duration(c.RefreshSeconds)*time.Second)
		})
		wg.Go(func() {
			var commands atomic.Int64
			scrapeCtx := context.WithValue(ctx, metricsCommandKey{}, &commands)
			requests := scrape(scrapeCtx, mux, c, start, end)
			r.Scrape = &scrapeMetrics{metrics: requests, Commands: commands.Load()}
		})
	}
	if c.Mode != "delivery-only" {
		wg.Go(func() { r.Ingest = ingest(ctx, mux, c, start, end) })
	}
	select {
	case <-ctx.Done():
	case <-time.After(time.Until(end)):
	}
	cancel()
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}
	if r.Scrape != nil {
		r.Scrape.RefreshCommands = refreshCommands.Load()
	}
	r.Server = delta(initial, snapshot(ctx, db))
	r.Resources = usageDelta(before, sample(id))
	if c.Mode != "ingestion-only" {
		m.delivery.WorkerErrors = int(worker.ProcessingErrorsTotal())
		if err := attemptErrors(ctx, attempts, &m.delivery); err != nil {
			return err
		}
	}
	m.summarize(r)
	// A canceled claim may still move a row from pending to processing
	// on the server. Four separate counts can count that row twice.
	var err error
	r.Queue, err = queueCounts(ctx, rows)
	if err != nil {
		return err
	}
	if err := checkTotal(r); err != nil {
		return err
	}
	if r.Delivery != nil && r.Queue["delivered"] < int64(r.Delivery.Success) {
		return fmt.Errorf("observed more delivery acknowledgements than stored deliveries")
	}
	return nil
}

func queueCounts(ctx context.Context, rows *mongo.Collection) (map[string]int64, error) {
	cur, err := rows.Aggregate(ctx, mongo.Pipeline{
		{{Key: "$group", Value: bson.M{"_id": "$status", "count": bson.M{"$sum": 1}}}},
	})
	if err != nil {
		return nil, err
	}
	var groups []struct {
		Status string `bson:"_id"`
		Count  int64  `bson:"count"`
	}
	if err := cur.All(ctx, &groups); err != nil {
		return nil, err
	}
	counts := map[string]int64{"pending": 0, "processing": 0, "failed": 0, "delivered": 0}
	for _, g := range groups {
		counts[g.Status] = g.Count
	}
	return counts, nil
}

// Each accepted event in this workload fans out to exactly one endpoint.
// Failed requests may have partially persisted, so no equality is implied.
func checkTotal(r *report) error {
	want := int64(r.Config.Backlog)
	if r.Ingest != nil {
		if r.Ingest.Errors != 0 {
			return nil
		}
		want += int64(r.Ingest.Success + r.Ingest.Late)
	}
	var total int64
	for _, n := range r.Queue {
		total += n
	}
	if total != want {
		return fmt.Errorf("delivery count %d, expected %d from seed and accepted requests", total, want)
	}
	return nil
}

// A worker canceled at the measurement boundary can leave a lease or record
// an interrupted attempt. Do not label shutdown cancellations as timeouts.
func attemptErrors(ctx context.Context, col *mongo.Collection, d *metrics) error {
	cur, err := col.Find(ctx, bson.M{"outcome": bson.M{"$ne": "delivered"}})
	if err != nil {
		return err
	}
	defer func() { _ = cur.Close(ctx) }()
	for cur.Next(ctx) {
		var a delivery.Attempt
		if err := cur.Decode(&a); err != nil {
			return err
		}
		if strings.Contains(a.Error, "context canceled") {
			d.ShutdownAttempts++
			continue
		}
		d.Errors++
		if strings.Contains(a.Error, "timeout") || strings.Contains(a.Error, "deadline exceeded") {
			d.Timeouts++
		}
	}
	return cur.Err()
}

// Absolute deadlines keep overload visible. A full handler pool drops that
// arrival instead of slowing the producer and hiding the offered load.
func ingest(ctx context.Context, h http.Handler, c config, start, end time.Time) *metrics {
	ctx = tenant.WithTenant(ctx, tid)
	return requests(ctx, h, c, start, end, http.StatusAccepted, func(ctx context.Context, i int) *http.Request {
		body := fmt.Sprintf(`{"source":"bench","event_type":"bench.delivery","data":{"n":%d}}`, i)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/events", strings.NewReader(body))
		req.Header.Set("Idempotency-Key", "live-"+strconv.Itoa(i))
		return req
	})
}

func scrape(ctx context.Context, h http.Handler, c config, start, end time.Time) *metrics {
	c.Rate = c.Scrapes
	return requests(ctx, h, c, start, end, http.StatusOK, func(ctx context.Context, _ int) *http.Request {
		return httptest.NewRequestWithContext(ctx, http.MethodGet, "/metrics", nil)
	})
}

// Use the same open-loop schedule and a separate concurrency bound per path.
func requests(ctx context.Context, h http.Handler, c config, start, end time.Time, want int,
	request func(context.Context, int) *http.Request,
) *metrics {
	var mu sync.Mutex
	var wg sync.WaitGroup
	var times []time.Duration
	s := &metrics{Target: c.Rate * c.Seconds}
	slots := make(chan struct{}, c.Ingesters)
	for i := 0; i < s.Target; i++ {
		due := start.Add(time.Second * time.Duration(i) / time.Duration(c.Rate))
		if wait := time.Until(due); wait > 0 {
			select {
			case <-ctx.Done():
			case <-time.After(wait):
			}
		}
		if ctx.Err() != nil || !time.Now().Before(end) {
			break
		}
		select {
		case slots <- struct{}{}:
			wg.Go(func() {
				defer func() { <-slots }()
				reqCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
				defer cancel()
				req := request(reqCtx, i)
				w := httptest.NewRecorder()
				begin := time.Now()
				h.ServeHTTP(w, req)
				done := time.Now()
				mu.Lock()
				defer mu.Unlock()
				s.Started++
				if w.Code != want {
					s.Errors++
					if w.Code == http.StatusServiceUnavailable {
						s.Unavailable++
					}
					if reqCtx.Err() == context.DeadlineExceeded {
						s.Timeouts++
					}
				} else if !done.Before(end) {
					s.Late++
				} else {
					s.Success++
					times = append(times, done.Sub(begin))
				}
			})
		default:
		}
	}
	wg.Wait()
	s.Skipped = s.Target - s.Started
	s.finish(c.Seconds, times)
	return s
}
