package handlers

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/database"
	"github.com/rajputomsingh/relay/internal/delivery"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/rajputomsingh/relay/internal/tracing"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// BenchmarkDeliveryTracing times concurrent HTTP ingestion through the
// last persisted successful attempt. Keep the event count fixed across
// runs so every mode sees the same MongoDB working set.
func BenchmarkDeliveryTracing(b *testing.B) {
	for _, mode := range []struct {
		name  string
		rate  float64
		stall bool
	}{
		{"disabled", 0, false},
		{"sampled10", 0.1, false},
		{"sampled100", 1, false},
		{"stalled100", 1, true},
	} {
		b.Run(mode.name, func(b *testing.B) {
			_, db := connectTestDB(b, "relay_bench_"+bson.NewObjectID().Hex())
			ctx, cancel := context.WithTimeout(b.Context(), 2*time.Minute)
			defer cancel()
			if err := database.EnsureMultiEndpointIndexes(ctx, db); err != nil {
				b.Fatal(err)
			}

			ctx = benchmarkTracing(ctx, b, mode.rate, mode.stall)
			hook := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusNoContent)
			}))
			defer hook.Close()
			events, endpoints := db.Collection("events"), db.Collection("endpoints")
			deliveries, attempts := db.Collection("deliveries"), db.Collection("delivery_attempts")
			if _, err := endpoints.InsertOne(ctx, bson.M{
				"tenant_id": testTenantID, "enabled": true, "url": hook.URL, "max_attempts": 1,
			}); err != nil {
				b.Fatal(err)
			}

			logger := slog.New(slog.DiscardHandler)
			agg := lifecycle.NewAggregator(events, deliveries)
			fanout := delivery.NewFanout(events, endpoints, deliveries, agg, logger)
			mux := http.NewServeMux()
			NewEventsHandler(events, deliveries, fanout, agg).Register(mux)
			worker := delivery.NewWorker(events, endpoints, deliveries, attempts, agg, delivery.Config{
				Concurrency: 4, PollInterval: time.Millisecond, LeaseDuration: 30 * time.Second,
				RequestTimeout: 3 * time.Second, AllowPrivateWebhookURLs: true, Logger: logger,
			})
			workCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() {
				defer close(done)
				worker.Run(workCtx)
			}()
			defer func() { stop(); <-done }()

			incoming := tenant.WithTenant(ctx, testTenantID)
			latencies := make([]time.Duration, b.N)
			var seq atomic.Int64
			b.SetParallelism(2)
			b.ReportAllocs()
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					i := seq.Add(1) - 1
					start := time.Now()
					body := strings.NewReader(`{"source":"bench","event_type":"order.created","data":{"amount":20}}`)
					r := httptest.NewRequestWithContext(incoming, http.MethodPost, "/v1/events", body)
					r.Header.Set("Idempotency-Key", bson.NewObjectID().Hex())
					res := httptest.NewRecorder()
					mux.ServeHTTP(res, r)
					latencies[i] = time.Since(start)
					if res.Code != http.StatusAccepted {
						b.Errorf("ingestion returned %d", res.Code)
						return
					}
				}
			})
			if b.Failed() {
				return
			}
			for {
				n, err := attempts.CountDocuments(ctx, bson.M{"outcome": "delivered"})
				if err != nil {
					b.Fatal(err)
				}
				if n >= int64(b.N) {
					break
				}
				time.Sleep(5 * time.Millisecond)
			}
			b.StopTimer()
			if n, err := attempts.CountDocuments(ctx, bson.M{}); err != nil || n != int64(b.N) {
				b.Fatalf("got %d attempts, want %d: %v", n, b.N, err)
			}
			slices.Sort(latencies)
			b.ReportMetric(float64(latencies[(b.N*95-1)/100].Microseconds()), "us/ingest-p95")
		})
	}
}

func benchmarkTracing(ctx context.Context, b *testing.B, rate float64, stall bool) context.Context {
	b.Helper()
	if rate == 0 {
		return ctx
	}
	started, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	collector := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		first.Do(func() { close(started) })
		if stall {
			<-release
		}
		w.Header().Set("Content-Type", "application/x-protobuf")
		w.WriteHeader(http.StatusOK)
	}))
	b.Cleanup(collector.Close)
	p, err := tracing.NewProvider(ctx, collector.URL, rate)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() {
		close(release)
		flush, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := p.Shutdown(flush); err != nil {
			b.Error(err)
		}
	})
	ctx = tracing.WithProvider(ctx, p)
	if stall {
		// Start timing with an export already blocked, even for small b.N.
		for range 512 {
			_, s := tracing.Start(ctx, "warmup")
			s.End()
		}
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			b.Fatal("collector never received a batch")
		}
	}

	return ctx
}
