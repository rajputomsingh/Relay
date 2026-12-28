package delivery

import (
	"context"
	"math"
	"sync"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// rateLimiter gates per-endpoint delivery throughput.
//
// Implementations must be safe for concurrent use. allow reports
// whether one request to the given endpoint may proceed now; when
// denied, the second return value is the estimated duration until
// at least one token is available. rps <= 0 means unlimited.
//
// throttledEndpoints returns the IDs of endpoints whose buckets
// currently have less than one token available. Calling this before
// claiming prevents spin-claiming rate-limited deliveries and avoids
// starving other endpoints.
type rateLimiter interface {
	allow(ctx context.Context, endpointID bson.ObjectID, rps int) (bool, time.Duration)
	throttledEndpoints(ctx context.Context) []bson.ObjectID
}

// localRateLimiter tracks per-endpoint request rates using in-process
// token buckets. Buckets are created lazily and never removed unless
// an endpoint's limit is disabled — the number of endpoints is
// operator-controlled and small.
//
// Capacity equals the configured rate, allowing one-second bursts.
// Long-run throughput is bounded by the configured rate per Relay
// instance. Use mongoRateLimiter when running multiple Relay replicas.
type localRateLimiter struct {
	mu      sync.Mutex
	buckets map[bson.ObjectID]*tokenBucket
}

type tokenBucket struct {
	rate     float64
	capacity float64
	tokens   float64
	last     time.Time
}

func newLocalRateLimiter() *localRateLimiter {
	return &localRateLimiter{
		buckets: make(map[bson.ObjectID]*tokenBucket),
	}
}

// allow reports whether one request to the given endpoint may proceed
// now. rps <= 0 means unlimited. When denied, the second return value
// is the estimated duration until at least one token is available.
func (r *localRateLimiter) allow(
	ctx context.Context,
	endpointID bson.ObjectID,
	rps int,
) (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()

	if rps <= 0 {
		delete(r.buckets, endpointID)
		return true, 0
	}

	bucket, ok := r.buckets[endpointID]
	now := time.Now()

	if !ok {
		// First use: start with one token already consumed.
		r.buckets[endpointID] = &tokenBucket{
			rate:     float64(rps),
			capacity: float64(rps),
			tokens:   float64(rps) - 1,
			last:     now,
		}
		return true, 0
	}

	if bucket.rate != float64(rps) {
		bucket.rate = float64(rps)
		bucket.capacity = float64(rps)
	}

	elapsed := now.Sub(bucket.last).Seconds()
	if elapsed > 0 {
		bucket.tokens += elapsed * bucket.rate
	}
	if bucket.tokens > bucket.capacity {
		bucket.tokens = bucket.capacity
	}
	bucket.last = now

	if bucket.tokens < 1 {
		deficit := 1.0 - bucket.tokens
		wait := time.Duration(math.Ceil((deficit / bucket.rate) * float64(time.Second)))
		if wait <= 0 {
			wait = time.Millisecond
		}
		return false, wait
	}

	bucket.tokens--
	return true, 0
}

// throttledEndpoints returns the IDs of endpoints whose buckets
// currently have less than one token available.
func (r *localRateLimiter) throttledEndpoints(ctx context.Context) []bson.ObjectID {
	r.mu.Lock()
	defer r.mu.Unlock()

	if len(r.buckets) == 0 {
		return nil
	}

	now := time.Now()
	var throttled []bson.ObjectID
	for id, bucket := range r.buckets {
		if bucket.rate <= 0 {
			continue
		}
		elapsed := now.Sub(bucket.last).Seconds()
		projected := bucket.tokens
		if elapsed > 0 {
			projected += elapsed * bucket.rate
		}
		if projected > bucket.capacity {
			projected = bucket.capacity
		}
		if projected < 1 {
			throttled = append(throttled, id)
		}
	}
	return throttled
}
