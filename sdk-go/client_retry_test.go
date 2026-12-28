package relay

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

// retryTestServer always responds 500, so every attempt is retryable.
func retryTestServer(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
}

func newRetryTestClient(url string) *Client {
	return NewClient("test-key", WithBaseURL(url))
}

// 1. Context cancelled during backoff → returns promptly with context.Canceled.
func TestDo_ContextCancelledDuringBackoff(t *testing.T) {
	srv := retryTestServer(t)
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(50 * time.Millisecond)
		cancel()
	}()

	c := newRetryTestClient(srv.URL)
	start := time.Now()
	_, err := c.ListEvents(ctx, ListEventsParams{})
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("returned too slowly after cancel: %v", elapsed)
	}
}

// 2. Deadline expires during retry → returns promptly with context.DeadlineExceeded.
func TestDo_DeadlineExpiresDuringRetry(t *testing.T) {
	srv := retryTestServer(t)
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()

	c := newRetryTestClient(srv.URL)
	start := time.Now()
	_, err := c.ListEvents(ctx, ListEventsParams{})
	elapsed := time.Since(start)

	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.DeadlineExceeded, got %v", err)
	}
	if elapsed > 1*time.Second {
		t.Fatalf("returned too slowly after deadline: %v", elapsed)
	}
}

// 3. Already-cancelled context → returns immediately, zero server hits.
func TestDo_AlreadyCancelledContext(t *testing.T) {
	var hits int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	c := newRetryTestClient(srv.URL)
	start := time.Now()
	_, err := c.ListEvents(ctx, ListEventsParams{})
	elapsed := time.Since(start)

	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if hits != 0 {
		t.Fatalf("expected 0 server hits, got %d", hits)
	}
	if elapsed > 100*time.Millisecond {
		t.Fatalf("returned too slowly: %v", elapsed)
	}
}

// 4. No sleep after the final failed attempt.
func TestDo_NoSleepAfterFinalAttempt(t *testing.T) {
	srv := retryTestServer(t)
	defer srv.Close()

	c := newRetryTestClient(srv.URL)
	start := time.Now()
	_, err := c.ListEvents(context.Background(), ListEventsParams{})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("expected error, got nil")
	}

	// With the fix, elapsed is bounded by the sum of intermediate backoffs
	// (attempts 0..MaxRetries-1) with no final sleep. Set a generous upper
	// bound based on your DefaultRetryConfig; adjust if you change it.
	const maxExpected = 5 * time.Second
	if elapsed > maxExpected {
		t.Fatalf("retry took too long (%v) — likely sleeping after the final attempt", elapsed)
	}
}
