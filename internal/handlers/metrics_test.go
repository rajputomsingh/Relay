package handlers

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/rajputomsingh/relay/internal/auth"
)

type fakeMetricsStore struct {
	snapshot metricsSnapshot
	err      error
	called   bool
}

func (s *fakeMetricsStore) Snapshot(
	_ context.Context,
) (metricsSnapshot, error) {
	s.called = true
	return s.snapshot, s.err
}

func newTestMetricsHandler(store metricsStore) *MetricsHandler {
	return &MetricsHandler{store: store}
}

// performMetricsRequest sends requests through the real authentication
// middleware and metrics route.
func performMetricsRequest(
	handler *MetricsHandler,
	method string,
	apiKey string,
) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	handler.Register(mux)

	protected := auth.OperatorMiddleware("correct-key")(mux)

	req := httptest.NewRequest(method, "/metrics", nil)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	recorder := httptest.NewRecorder()
	protected.ServeHTTP(recorder, req)

	return recorder
}

func TestMetricsHandlerRejectsUnauthorizedRequests(t *testing.T) {
	tests := []struct {
		name   string
		apiKey string
	}{
		{
			name:   "missing API key",
			apiKey: "",
		},
		{
			name:   "invalid API key",
			apiKey: "wrong-key",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			store := &fakeMetricsStore{}
			handler := newTestMetricsHandler(store)

			recorder := performMetricsRequest(
				handler,
				http.MethodGet,
				tt.apiKey,
			)

			if recorder.Code != http.StatusUnauthorized {
				t.Fatalf(
					"status = %d, want %d",
					recorder.Code,
					http.StatusUnauthorized,
				)
			}

			if store.called {
				t.Fatal("metrics store was called for an unauthorized request")
			}
		})
	}
}

func TestMetricsHandlerRejectsNonGETRequests(t *testing.T) {
	store := &fakeMetricsStore{}
	handler := newTestMetricsHandler(store)

	recorder := performMetricsRequest(
		handler,
		http.MethodPost,
		"correct-key",
	)

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf(
			"status = %d, want %d",
			recorder.Code,
			http.StatusMethodNotAllowed,
		)
	}

	if store.called {
		t.Fatal("store was called for a non-GET request")
	}
}

func TestMetricsColdScrapeDoesNotQueryStore(t *testing.T) {
	store := &fakeMetricsStore{}
	h := newTestMetricsHandler(store)
	rec := performMetricsRequest(h, http.MethodGet, "correct-key")
	if rec.Code != http.StatusServiceUnavailable || store.called {
		t.Fatalf("cold scrape: status %d, store called %t", rec.Code, store.called)
	}
}

func TestMetricsHandlerWritesPrometheusMetrics(t *testing.T) {
	store := &fakeMetricsStore{
		snapshot: metricsSnapshot{
			EventCounts: map[string]int64{
				"pending":    3,
				"processing": 1,
				"delivered":  7,
				"failed":     2,
				"disabled":   0,
			},
			AttemptsTotal: 12,
			RetriesTotal:  4,
			DurationBucketCounts: map[int64]int64{
				100:   2,
				500:   5,
				1000:  7,
				5000:  9,
				10000: 11,
			},
			DurationCount:      12,
			DurationSumSeconds: 8.75,
		},
	}

	handler := newTestMetricsHandler(store)
	if err := handler.refresh(t.Context(), time.Minute); err != nil {
		t.Fatal(err)
	}
	store.called = false
	recorder := performMetricsRequest(
		handler,
		http.MethodGet,
		"correct-key",
	)

	if recorder.Code != http.StatusOK {
		t.Fatalf(
			"status = %d, want %d; body: %s",
			recorder.Code,
			http.StatusOK,
			recorder.Body.String(),
		)
	}

	if got := recorder.Header().Get("Content-Type"); got !=
		"text/plain; version=0.0.4; charset=utf-8" {
		t.Errorf("Content-Type = %q", got)
	}

	if got := recorder.Header().Get("Cache-Control"); got != "no-store" {
		t.Errorf("Cache-Control = %q, want no-store", got)
	}

	body := recorder.Body.String()

	expectedMetrics := []string{
		"# TYPE relay_events gauge",
		`relay_events{status="pending"} 3`,
		`relay_events{status="processing"} 1`,
		`relay_events{status="delivered"} 7`,
		`relay_events{status="failed"} 2`,
		`relay_events{status="disabled"} 0`,
		"# TYPE relay_delivery_attempts gauge",
		"relay_delivery_attempts 12",
		"# TYPE relay_delivery_retries gauge",
		"relay_delivery_retries 4",
		"# TYPE relay_delivery_duration_seconds histogram",
		`relay_delivery_duration_seconds_bucket{le="100"} 2`,
		`relay_delivery_duration_seconds_bucket{le="500"} 5`,
		`relay_delivery_duration_seconds_bucket{le="1000"} 7`,
		`relay_delivery_duration_seconds_bucket{le="5000"} 9`,
		`relay_delivery_duration_seconds_bucket{le="10000"} 11`,
		`relay_delivery_duration_seconds_bucket{le="+Inf"} 12`,
		"relay_delivery_duration_seconds_sum 8.75",
		"relay_delivery_duration_seconds_count 12",
	}

	for _, expected := range expectedMetrics {
		if !strings.Contains(body, expected) {
			t.Errorf("metrics output missing %q", expected)
		}
	}

	if store.called {
		t.Fatal("scrape queried the store after refresh")
	}
}

func TestMetricsHandlerReturnsUnavailableOnStoreError(t *testing.T) {
	store := &fakeMetricsStore{
		err: errors.New("sensitive database connection details"),
	}

	handler := newTestMetricsHandler(store)
	if err := handler.refresh(t.Context(), time.Minute); !errors.Is(err, store.err) {
		t.Fatalf("unexpected refresh error: %v", err)
	}
	recorder := performMetricsRequest(
		handler,
		http.MethodGet,
		"correct-key",
	)

	if recorder.Code != http.StatusServiceUnavailable {
		t.Fatalf(
			"status = %d, want %d",
			recorder.Code,
			http.StatusServiceUnavailable,
		)
	}

	if !strings.Contains(
		recorder.Body.String(),
		"metrics temporarily unavailable",
	) {
		t.Errorf("response does not contain the expected generic error")
	}

	if strings.Contains(
		recorder.Body.String(),
		"sensitive database connection details",
	) {
		t.Error("response leaked internal database error details")
	}
}

type recoveringMetricsStore struct {
	calls int
}

func (s *recoveringMetricsStore) Snapshot(context.Context) (metricsSnapshot, error) {
	s.calls++
	switch s.calls {
	case 1:
		return metricsSnapshot{AttemptsTotal: 7}, nil
	case 2, 3, 4:
		return metricsSnapshot{AttemptsTotal: 8}, errors.New("incomplete refresh")
	default:
		return metricsSnapshot{AttemptsTotal: 8}, nil
	}
}

func TestMetricsServeLastGoodUntilExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 10 * time.Second
		store := &recoveringMetricsStore{}
		health := &fakeWorkerHealth{inFlight: 1}
		h := newTestMetricsHandler(store).WithWorkerHealth(health)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		go h.Run(ctx, interval)
		synctest.Wait()

		check := func(attempts, inFlight string) {
			t.Helper()
			rec := performMetricsRequest(h, http.MethodGet, "correct-key")
			body := rec.Body.String()
			if rec.Code != http.StatusOK ||
				!strings.Contains(body, "relay_delivery_attempts "+attempts+"\n") ||
				!strings.Contains(body, "relay_worker_in_flight_deliveries "+inFlight+"\n") {
				t.Fatalf("unexpected metrics (%d): %s", rec.Code, body)
			}
		}
		check("7", "1")
		health.inFlight = 2
		time.Sleep(3*interval - time.Nanosecond)
		synctest.Wait()
		check("7", "2")

		time.Sleep(time.Nanosecond)
		synctest.Wait()
		rec := performMetricsRequest(h, http.MethodGet, "correct-key")
		if rec.Code != http.StatusServiceUnavailable || rec.Body.String() != "metrics temporarily unavailable\n" {
			t.Fatalf("expired snapshot: %d %s", rec.Code, rec.Body)
		}
		time.Sleep(interval)
		synctest.Wait()
		check("8", "2")

		cancel()
		synctest.Wait()
		restarted := newTestMetricsHandler(store)
		if got := performMetricsRequest(restarted, http.MethodGet, "correct-key"); got.Code != http.StatusServiceUnavailable {
			t.Fatalf("new handler inherited a snapshot: %d", got.Code)
		}
		ctx, cancel = context.WithCancel(t.Context())
		defer cancel()
		go restarted.Run(ctx, interval)
		synctest.Wait()
		got := performMetricsRequest(restarted, http.MethodGet, "correct-key")
		if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "relay_delivery_attempts 8\n") {
			t.Fatalf("snapshot not rebuilt: %d %s", got.Code, got.Body)
		}
	})
}

type slowMetricsStore struct {
	calls atomic.Int32
}

func (s *slowMetricsStore) Snapshot(ctx context.Context) (metricsSnapshot, error) {
	if s.calls.Add(1) == 1 {
		time.Sleep(time.Second)
		return metricsSnapshot{AttemptsTotal: 1}, nil
	}
	// Simulate a driver returning data even after a cancellation or timeout.
	<-ctx.Done()
	return metricsSnapshot{AttemptsTotal: 2}, nil
}

func TestMetricsSlowRefreshAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &slowMetricsStore{}
		h := newTestMetricsHandler(store)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		const interval = 10 * time.Second
		start := time.Now()
		done := make(chan struct{})
		go func() {
			defer close(done)
			h.Run(ctx, interval)
		}()
		synctest.Wait()
		time.Sleep(interval)
		synctest.Wait()
		if got := store.calls.Load(); got != 2 {
			t.Fatalf("refreshes = %d, want 2", got)
		}
		for range 10 {
			got := performMetricsRequest(h, http.MethodGet, "correct-key")
			if got.Code != http.StatusOK || !strings.Contains(got.Body.String(), "relay_delivery_attempts 1\n") {
				t.Fatalf("scrape during refresh: %d %s", got.Code, got.Body)
			}
		}
		if time.Since(start) != interval || store.calls.Load() != 2 {
			t.Fatal("scrapes waited for or triggered a database read")
		}
		time.Sleep(2 * interval)
		synctest.Wait()
		// The first read took one second. At 30s its publication is
		// only 29s old. Failed reads must not move this boundary.
		if got := performMetricsRequest(h, http.MethodGet, "correct-key"); got.Code != http.StatusOK {
			t.Fatalf("snapshot expired before three intervals since publication: %d", got.Code)
		}
		time.Sleep(time.Second)
		if got := performMetricsRequest(h, http.MethodGet, "correct-key"); got.Code != http.StatusServiceUnavailable {
			t.Fatalf("expired snapshot returned %d", got.Code)
		}
		cancel()
		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("shutdown did not interrupt the refresh")
		}
		if got := performMetricsRequest(h, http.MethodGet, "correct-key"); got.Code != http.StatusServiceUnavailable {
			t.Fatal("shutdown published canceled data")
		}
	})
}

type heldScrape struct {
	*httptest.ResponseRecorder
	resume <-chan struct{}
}

func (w heldScrape) Write(p []byte) (int, error) {
	<-w.resume
	return w.ResponseRecorder.Write(p)
}

func TestMetricsScrapesDuringPublication(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeMetricsStore{snapshot: metricsSnapshot{AttemptsTotal: 1}}
		h := newTestMetricsHandler(store)
		publish := func() string {
			t.Helper()
			if err := h.refresh(t.Context(), time.Minute); err != nil {
				t.Fatal(err)
			}
			return performMetricsRequest(h, http.MethodGet, "correct-key").Body.String()
		}
		first := publish()

		// Hold the actual response bytes across publication. A slow client
		// must neither block a refresh nor see its buffer overwritten.
		resume := make(chan struct{})
		var held [4]*httptest.ResponseRecorder
		for i := range held {
			held[i] = httptest.NewRecorder()
			go h.serve(heldScrape{held[i], resume}, httptest.NewRequest(http.MethodGet, "/metrics", nil))
		}
		synctest.Wait()
		store.snapshot.AttemptsTotal++
		second := publish()
		close(resume)
		synctest.Wait()
		if first == second || !strings.Contains(second, "relay_delivery_attempts 2\n") {
			t.Fatal("new scrape missed publication")
		}
		for _, rec := range held {
			if rec.Code != http.StatusOK || rec.Body.String() != first {
				t.Fatal("slow scrape received a mixed snapshot")
			}
		}
	})
}

func TestWriteMetricsHandlesEmptySnapshot(t *testing.T) {
	snapshot := metricsSnapshot{
		EventCounts:          map[string]int64{},
		DurationBucketCounts: map[int64]int64{},
	}

	recorder := httptest.NewRecorder()
	writeMetrics(recorder, snapshot)

	body := recorder.Body.String()

	expectedMetrics := []string{
		`relay_events{status="pending"} 0`,
		`relay_events{status="delivered"} 0`,
		"relay_delivery_attempts 0",
		"relay_delivery_retries 0",
		`relay_delivery_duration_seconds_bucket{le="+Inf"} 0`,
		"relay_delivery_duration_seconds_sum 0",
		"relay_delivery_duration_seconds_count 0",
	}

	for _, expected := range expectedMetrics {
		if !strings.Contains(body, expected) {
			t.Errorf("empty snapshot output missing %q", expected)
		}
	}
}
