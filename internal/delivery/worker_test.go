package delivery

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/security"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type stubWorkerResolver struct {
	fn func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func (s stubWorkerResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return s.fn(ctx, network, host)
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)
	tests := []struct {
		name   string
		value  string
		want   time.Duration
		wantOK bool
	}{
		{name: "seconds", value: "30", want: 30 * time.Second, wantOK: true},
		{name: "trimmed seconds", value: " 30 ", want: 30 * time.Second, wantOK: true},
		{name: "zero seconds", value: "0", wantOK: true},
		{name: "seconds at maximum", value: "300", want: 5 * time.Minute, wantOK: true},
		{name: "seconds above maximum", value: "301", want: 5 * time.Minute, wantOK: true},
		{
			name:   "overflowing seconds are capped",
			value:  "999999999999999999999999999999999999",
			want:   5 * time.Minute,
			wantOK: true,
		},
		{name: "http date", value: now.Add(2 * time.Minute).Format(http.TimeFormat), want: 2 * time.Minute, wantOK: true},
		{name: "http date at maximum", value: now.Add(5 * time.Minute).Format(http.TimeFormat), want: 5 * time.Minute, wantOK: true},
		{name: "http date above maximum", value: now.Add(8 * time.Minute).Format(http.TimeFormat), want: 5 * time.Minute, wantOK: true},
		{name: "expired http date", value: now.Add(-time.Second).Format(http.TimeFormat)},
		{name: "malformed", value: "tomorrow"},
		{name: "negative seconds", value: "-1"},
		{name: "fractional seconds", value: "1.5"},
		{name: "missing", value: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := parseRetryAfter(tt.value, now)
			if ok != tt.wantOK {
				t.Fatalf("parseRetryAfter(%q) ok = %t; want %t", tt.value, ok, tt.wantOK)
			}
			if got != tt.want {
				t.Errorf("parseRetryAfter(%q) = %v; want %v", tt.value, got, tt.want)
			}
		})
	}
}

func TestParseRetryAfterValuesRejectsMultipleHeaders(t *testing.T) {
	now := time.Date(2026, time.December, 4, 12, 0, 0, 0, time.UTC)
	if _, ok := parseRetryAfterValues([]string{"0", "300"}, now); ok {
		t.Fatal("multiple Retry-After values should use the existing backoff")
	}
}

func TestRetryDelay(t *testing.T) {
	worker := NewWorker(nil, nil, nil, nil, nil, Config{
		PollInterval:   2 * time.Second,
		RequestTimeout: 10 * time.Second,
		LeaseDuration:  30 * time.Second,
		Concurrency:    1,
	})

	tests := []struct {
		name    string
		attempt int
		min     time.Duration
		max     time.Duration
	}{
		{"first attempt", 1, 2 * time.Second, 2500 * time.Millisecond},
		{"second attempt", 2, 4 * time.Second, 5 * time.Second},
		{"third attempt", 3, 8 * time.Second, 10 * time.Second},
		{"capped backoff", 10, 5 * time.Minute, 6*time.Minute + 15*time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			delay := worker.retryDelay(tt.attempt)

			if delay < tt.min || delay > tt.max {
				t.Fatalf(
					"retryDelay(%d) = %v; want between %v and %v",
					tt.attempt,
					delay,
					tt.min,
					tt.max,
				)
			}
		})
	}
}

func TestWorkerDoesNotFollowRedirects(t *testing.T) {
	worker := NewWorker(nil, nil, nil, nil, nil, Config{
		PollInterval:   2 * time.Second,
		RequestTimeout: 10 * time.Second,
		LeaseDuration:  30 * time.Second,
		Concurrency:    1,
	})

	req, err := http.NewRequest(
		http.MethodGet,
		"https://example.com/redirect",
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	err = worker.client.CheckRedirect(req, nil)
	if err != http.ErrUseLastResponse {
		t.Fatalf("CheckRedirect() = %v; want %v", err, http.ErrUseLastResponse)
	}
}

func TestValidateConfig(t *testing.T) {
	valid := Config{
		PollInterval:   2 * time.Second,
		RequestTimeout: 10 * time.Second,
		LeaseDuration:  30 * time.Second,
		Concurrency:    1,
	}
	tests := []struct {
		name    string
		modify  func(*Config)
		wantErr bool
	}{
		{
			name:   "valid configuration",
			modify: func(*Config) {},
		},
		{
			name: "zero poll interval",
			modify: func(c *Config) {
				c.PollInterval = 0
			},
			wantErr: true,
		},
		{
			name: "negative poll interval",
			modify: func(c *Config) {
				c.PollInterval = -time.Second
			},
			wantErr: true,
		},
		{
			name: "zero request timeout",
			modify: func(c *Config) {
				c.RequestTimeout = 0
			},
			wantErr: true,
		},
		{
			name: "negative request timeout",
			modify: func(c *Config) {
				c.RequestTimeout = -time.Second
			},
			wantErr: true,
		},
		{
			name: "zero lease duration",
			modify: func(c *Config) {
				c.LeaseDuration = 0
			},
			wantErr: true,
		},
		{
			name: "lease shorter than request timeout",
			modify: func(c *Config) {
				c.LeaseDuration = 9 * time.Second
			},
			wantErr: true,
		},
		{
			name: "lease equals request timeout",
			modify: func(c *Config) {
				c.LeaseDuration = c.RequestTimeout
			},
			wantErr: true,
		},
		{
			name: "zero concurrency",
			modify: func(c *Config) {
				c.Concurrency = 0
			},
			wantErr: true,
		},
		{
			name: "negative concurrency",
			modify: func(c *Config) {
				c.Concurrency = -1
			},
			wantErr: true,
		},
		{
			name: "concurrency above maximum",
			modify: func(c *Config) {
				c.Concurrency = 33
			},
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := valid
			tt.modify(&cfg)

			worker := NewWorker(nil, nil, nil, nil, nil, cfg)
			err := worker.validateConfig()

			if (err != nil) != tt.wantErr {
				t.Fatalf(
					"validateConfig() error = %v, wantErr %v",
					err,
					tt.wantErr,
				)
			}
		})
	}
}

// ---------------------------------------------------------------
// Rate limiter
// ---------------------------------------------------------------

func TestRateLimiterUnlimited(t *testing.T) {
	rl := newLocalRateLimiter()
	id := bson.NewObjectID()

	for i := 0; i < 1000; i++ {
		allowed, retryAfter := rl.allow(context.Background(), id, 0)
		if !allowed || retryAfter != 0 {
			t.Fatalf("unlimited limiter denied request %d: allowed=%v retryAfter=%v", i, allowed, retryAfter)
		}
	}
}

func TestRateLimiterRespectsRate(t *testing.T) {
	rl := newLocalRateLimiter()
	id := bson.NewObjectID()

	const rps = 5

	for i := 0; i < rps; i++ {
		if allowed, _ := rl.allow(context.Background(), id, rps); !allowed {
			t.Fatalf("request %d within capacity was denied", i)
		}
	}

	allowed, retryAfter := rl.allow(context.Background(), id, rps)
	if allowed {
		t.Fatal("request beyond capacity was allowed")
	}
	if retryAfter <= 0 || retryAfter > time.Second {
		t.Fatalf("retryAfter = %v; want in (0, 1s]", retryAfter)
	}
}

func TestRateLimiterRefillsOverTime(t *testing.T) {
	rl := newLocalRateLimiter()
	id := bson.NewObjectID()

	const rps = 10

	for i := 0; i < rps; i++ {
		rl.allow(context.Background(), id, rps)
	}
	if allowed, _ := rl.allow(context.Background(), id, rps); allowed {
		t.Fatal("bucket should be empty")
	}

	time.Sleep(250 * time.Millisecond)

	if allowed, _ := rl.allow(context.Background(), id, rps); !allowed {
		t.Fatal("bucket should have refilled at least one token")
	}
}

func TestRateLimiterIndependentPerEndpoint(t *testing.T) {
	rl := newLocalRateLimiter()
	a := bson.NewObjectID()
	b := bson.NewObjectID()

	for i := 0; i < 3; i++ {
		rl.allow(context.Background(), a, 3)
	}
	if allowed, _ := rl.allow(context.Background(), a, 3); allowed {
		t.Fatal("A should be exhausted")
	}

	if allowed, _ := rl.allow(context.Background(), b, 3); !allowed {
		t.Fatal("B should have full capacity")
	}
}

func TestRateLimiterThrottledEndpointsAndDynamicUpdates(t *testing.T) {
	rl := newLocalRateLimiter()
	throttledID := bson.NewObjectID()
	healthyID := bson.NewObjectID()

	// Consume the single token for throttledID (1 RPS) and one of two for healthyID.
	if allowed, _ := rl.allow(context.Background(), throttledID, 1); !allowed {
		t.Fatal("initial request for throttledID should be allowed")
	}
	if allowed, _ := rl.allow(context.Background(), healthyID, 2); !allowed {
		t.Fatal("initial request for healthyID should be allowed")
	}

	throttled := rl.throttledEndpoints(context.Background())
	if len(throttled) != 1 || throttled[0] != throttledID {
		t.Fatalf("throttledEndpoints() = %v; want [%s]", throttled, throttledID.Hex())
	}

	// Disabling the rate limit (rps=0) immediately clears the bucket.
	if allowed, retryAfter := rl.allow(context.Background(), throttledID, 0); !allowed || retryAfter != 0 {
		t.Fatalf("allow with rps=0 got (%v, %v); want (true, 0)", allowed, retryAfter)
	}
	if got := rl.throttledEndpoints(context.Background()); len(got) != 0 {
		t.Fatalf("throttledEndpoints() after disabling = %v; want empty", got)
	}

	// Lowering RPS dynamically constrains the existing bucket.
	if allowed, _ := rl.allow(context.Background(), healthyID, 1); !allowed {
		t.Fatal("second request should succeed after clamping capacity")
	}
	if allowed, _ := rl.allow(context.Background(), healthyID, 1); allowed {
		t.Fatal("third request should be denied at updated rate=1")
	}
}

func TestRateLimitDeferralDelay(t *testing.T) {
	if got := rateLimitDeferralDelay(10 * time.Millisecond); got != minRateLimitDeferral {
		t.Errorf("rateLimitDeferralDelay(10ms) = %v; want %v", got, minRateLimitDeferral)
	}
	if got := rateLimitDeferralDelay(500 * time.Millisecond); got != 500*time.Millisecond {
		t.Errorf("rateLimitDeferralDelay(500ms) = %v; want 500ms", got)
	}
}

func TestWorkerRecordPollOutcome(t *testing.T) {
	newTestWorker := func() *Worker {
		return NewWorker(nil, nil, nil, nil, nil, Config{
			PollInterval:   time.Second,
			RequestTimeout: 5 * time.Second,
			LeaseDuration:  30 * time.Second,
			Concurrency:    1,
		})
	}

	t.Run("successful delivery updates polled and processed timestamps", func(t *testing.T) {
		w := newTestWorker()
		t1 := time.Date(2026, time.December, 9, 10, 0, 0, 0, time.UTC)

		if shouldLog := w.recordPollOutcome(nil, nil, t1); shouldLog {
			t.Fatal("shouldLog = true; want false on nil error")
		}
		if !w.LastPolledAt().Equal(t1) {
			t.Errorf("LastPolledAt = %v; want %v", w.LastPolledAt(), t1)
		}
		if !w.LastProcessedAt().Equal(t1) {
			t.Errorf("LastProcessedAt = %v; want %v", w.LastProcessedAt(), t1)
		}
		if w.ProcessingErrorsTotal() != 0 {
			t.Errorf("ProcessingErrorsTotal = %d; want 0", w.ProcessingErrorsTotal())
		}
	})

	t.Run("empty queue updates polled timestamp only", func(t *testing.T) {
		w := newTestWorker()
		t1 := time.Date(2026, time.December, 9, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(5 * time.Second)

		w.recordPollOutcome(nil, nil, t1)
		if shouldLog := w.recordPollOutcome(fmt.Errorf("wrapped: %w", mongo.ErrNoDocuments), nil, t2); shouldLog {
			t.Fatal("shouldLog = true; want false on ErrNoDocuments")
		}
		if !w.LastPolledAt().Equal(t2) {
			t.Errorf("LastPolledAt = %v; want %v", w.LastPolledAt(), t2)
		}
		if !w.LastProcessedAt().Equal(t1) {
			t.Errorf("LastProcessedAt = %v; want %v (unchanged)", w.LastProcessedAt(), t1)
		}
		if w.ProcessingErrorsTotal() != 0 {
			t.Errorf("ProcessingErrorsTotal = %d; want 0", w.ProcessingErrorsTotal())
		}
	})

	t.Run("rate limit deferral does not advance polled or processed timestamps", func(t *testing.T) {
		w := newTestWorker()
		t1 := time.Date(2026, time.December, 9, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(30 * time.Second)

		w.recordPollOutcome(nil, nil, t1)
		if shouldLog := w.recordPollOutcome(errRateLimited, nil, t2); shouldLog {
			t.Fatal("shouldLog = true; want false on errRateLimited")
		}
		if !w.LastPolledAt().Equal(t1) {
			t.Errorf("LastPolledAt = %v; want %v (rate limit must not mask staleness)", w.LastPolledAt(), t1)
		}
		if !w.LastProcessedAt().Equal(t1) {
			t.Errorf("LastProcessedAt = %v; want %v (unchanged)", w.LastProcessedAt(), t1)
		}
		if w.ProcessingErrorsTotal() != 0 {
			t.Errorf("ProcessingErrorsTotal = %d; want 0", w.ProcessingErrorsTotal())
		}
	})

	t.Run("processing error increments counter without advancing timestamps", func(t *testing.T) {
		w := newTestWorker()
		t1 := time.Date(2026, time.December, 9, 10, 0, 0, 0, time.UTC)
		t2 := t1.Add(10 * time.Second)

		w.recordPollOutcome(nil, nil, t1)
		if shouldLog := w.recordPollOutcome(errors.New("mongo timeout"), nil, t2); !shouldLog {
			t.Fatal("shouldLog = false; want true on processing error")
		}
		if !w.LastPolledAt().Equal(t1) {
			t.Errorf("LastPolledAt = %v; want %v", w.LastPolledAt(), t1)
		}
		if !w.LastProcessedAt().Equal(t1) {
			t.Errorf("LastProcessedAt = %v; want %v", w.LastProcessedAt(), t1)
		}
		if w.ProcessingErrorsTotal() != 1 {
			t.Errorf("ProcessingErrorsTotal = %d; want 1", w.ProcessingErrorsTotal())
		}

		// Context cancellation should not increment processingErrorsTotal.
		if shouldLog := w.recordPollOutcome(context.Canceled, context.Canceled, t2); shouldLog {
			t.Fatal("shouldLog = true; want false when ctx is canceled")
		}
		if w.ProcessingErrorsTotal() != 1 {
			t.Errorf("ProcessingErrorsTotal = %d; want 1 after canceled ctx", w.ProcessingErrorsTotal())
		}
	})
}

func TestWorkerHTTPClientBlocksSSRFAndDNSRebinding(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	port := strings.TrimPrefix(srv.URL, "http://127.0.0.1:")

	t.Run("default worker blocks literal loopback destination", func(t *testing.T) {
		w := NewWorker(nil, nil, nil, nil, nil, Config{
			PollInterval:   time.Second,
			RequestTimeout: 5 * time.Second,
			LeaseDuration:  30 * time.Second,
			Concurrency:    1,
		})

		_, err := w.client.Post(srv.URL, "application/json", nil)
		if !errors.Is(err, security.ErrBlockedDestination) {
			t.Fatalf("expected ErrBlockedDestination, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 requests to loopback server, got %d", hits.Load())
		}
	})

	t.Run("default worker blocks hostname rebinding from public IP to loopback", func(t *testing.T) {
		var calls atomic.Int32
		rebindResolver := stubWorkerResolver{
			fn: func(context.Context, string, string) ([]netip.Addr, error) {
				if calls.Add(1) == 1 {
					return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
				}
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			},
		}

		w := newWorkerWithResolver(nil, nil, nil, nil, nil, Config{
			PollInterval:   time.Second,
			RequestTimeout: 5 * time.Second,
			LeaseDuration:  30 * time.Second,
			Concurrency:    1,
		}, rebindResolver)

		targetURL := "http://rebind.example.com:" + port + "/hook"
		if err := w.validateEndpointURL(context.Background(), targetURL); err != nil {
			t.Fatalf("initial claim validation with public IP failed unexpectedly: %v", err)
		}

		_, err := w.client.Post(targetURL, "application/json", nil)
		if !errors.Is(err, security.ErrBlockedDestination) {
			t.Fatalf("expected ErrBlockedDestination at dial time, got %v", err)
		}
		if hits.Load() != 0 {
			t.Fatalf("expected 0 requests on rebound dial, got %d", hits.Load())
		}
	})

	t.Run("claim validation blocks private DNS and internal hostnames", func(t *testing.T) {
		w := newWorkerWithResolver(nil, nil, nil, nil, nil, Config{
			PollInterval:   time.Second,
			RequestTimeout: 5 * time.Second,
			LeaseDuration:  30 * time.Second,
			Concurrency:    1,
		}, stubWorkerResolver{
			fn: func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
			},
		})

		for _, u := range []string{
			"http://169.254.169.254/latest/meta-data",
			"http://metadata.google.internal/computeMetadata/v1/",
			"https://internal.corp.example.com/hook",
		} {
			if err := w.validateEndpointURL(context.Background(), u); !errors.Is(err, security.ErrBlockedDestination) {
				t.Fatalf("validateEndpointURL(%q) error = %v, want ErrBlockedDestination", u, err)
			}
		}
	})

	t.Run("AllowPrivateWebhookURLs permits loopback delivery for dev/tests", func(t *testing.T) {
		w := NewWorker(nil, nil, nil, nil, nil, Config{
			PollInterval:            time.Second,
			RequestTimeout:          5 * time.Second,
			LeaseDuration:           30 * time.Second,
			Concurrency:             1,
			AllowPrivateWebhookURLs: true,
		})

		if err := w.validateEndpointURL(context.Background(), srv.URL); err != nil {
			t.Fatalf("validateEndpointURL failed with AllowPrivateWebhookURLs=true: %v", err)
		}
		resp, err := w.client.Post(srv.URL, "application/json", nil)
		if err != nil {
			t.Fatalf("client.Post failed with AllowPrivateWebhookURLs=true: %v", err)
		}
		_ = resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("status = %d, want 204", resp.StatusCode)
		}
		if hits.Load() != 1 {
			t.Fatalf("expected 1 hit, got %d", hits.Load())
		}
	})
}
