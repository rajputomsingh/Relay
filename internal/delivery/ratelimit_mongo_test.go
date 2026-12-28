package delivery

import (
	"context"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// newMongoRateLimiterTestDB creates an isolated database for a Mongo
// rate limiter test.
func newMongoRateLimiterTestDB(t *testing.T) *mongo.Collection {
	t.Helper()
	uri := os.Getenv("MONGODB_TEST_URI")
	if uri == "" {
		t.Skip("set MONGODB_TEST_URI to run MongoDB rate limiter tests")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}
	if err := client.Ping(ctx, nil); err != nil {
		t.Fatalf("ping mongo: %v", err)
	}
	db := client.Database("relay_ratelimit_test_" + bson.NewObjectID().Hex())
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = db.Drop(ctx)
		_ = client.Disconnect(ctx)
	})
	return db.Collection(rateLimitsCollection)
}
func TestMongoRateLimiterAllowsUpToRate(t *testing.T) {
	coll := newMongoRateLimiterTestDB(t)
	rl := newMongoRateLimiter(coll, nil)
	endpointID := bson.NewObjectID()
	ctx := context.Background()

	const rps = 5
	for i := 0; i < rps; i++ {
		allowed, _ := rl.allow(ctx, endpointID, rps)
		if !allowed {
			t.Fatalf("request %d within capacity was denied", i)
		}
	}
	allowed, retryAfter := rl.allow(ctx, endpointID, rps)
	if allowed {
		t.Fatal("request over capacity was allowed")
	}
	if retryAfter <= 0 {
		t.Fatalf("retryAfter = %v; want positive", retryAfter)
	}
}

func TestMongoRateLimiterRefillsOverTime(t *testing.T) {
	coll := newMongoRateLimiterTestDB(t)
	rl := newMongoRateLimiter(coll, nil)
	endpointID := bson.NewObjectID()
	ctx := context.Background()

	const rps = 10
	for i := 0; i < rps; i++ {
		rl.allow(ctx, endpointID, rps)
	}
	if allowed, _ := rl.allow(ctx, endpointID, rps); allowed {
		t.Fatal("bucket should be exhausted")
	}
	time.Sleep(250 * time.Millisecond)
	if allowed, _ := rl.allow(ctx, endpointID, rps); !allowed {
		t.Fatal("bucket should have refilled at least one token")
	}
}

func TestMongoRateLimiterUnlimited(t *testing.T) {
	coll := newMongoRateLimiterTestDB(t)
	rl := newMongoRateLimiter(coll, nil)
	endpointID := bson.NewObjectID()
	ctx := context.Background()

	for i := 0; i < 100; i++ {
		allowed, _ := rl.allow(ctx, endpointID, 0)
		if !allowed {
			t.Fatalf("unlimited limiter denied request %d", i)
		}
	}
}

func TestMongoRateLimiterConcurrentConsumeDoesNotExceedCapacity(t *testing.T) {
	coll := newMongoRateLimiterTestDB(t)
	rl := newMongoRateLimiter(coll, nil)
	endpointID := bson.NewObjectID()
	ctx := context.Background()

	const (
		rps       = 10
		goroutine = 100
	)
	var allowed atomic.Int64
	var wg sync.WaitGroup
	wg.Add(goroutine)
	for i := 0; i < goroutine; i++ {
		go func() {
			defer wg.Done()
			if ok, _ := rl.allow(ctx, endpointID, rps); ok {
				allowed.Add(1)
			}
		}()
	}
	wg.Wait()

	if got := allowed.Load(); got != rps {
		t.Fatalf("allowed = %d; want exactly %d (capacity)", got, rps)
	}
}

func TestMongoRateLimiterThrottledEndpoints(t *testing.T) {
	coll := newMongoRateLimiterTestDB(t)
	rl := newMongoRateLimiter(coll, nil)
	exhausted := bson.NewObjectID()
	healthy := bson.NewObjectID()
	ctx := context.Background()

	// Exhaust `exhausted` (1 rps, 1 token).
	if ok, _ := rl.allow(ctx, exhausted, 1); !ok {
		t.Fatal("initial request for exhausted should be allowed")
	}
	// Consume one of two tokens for `healthy`.
	if ok, _ := rl.allow(ctx, healthy, 2); !ok {
		t.Fatal("initial request for healthy should be allowed")
	}

	throttled := rl.throttledEndpoints(ctx)
	found := false
	for _, id := range throttled {
		if id == exhausted {
			found = true
		}
		if id == healthy {
			t.Fatalf("healthy endpoint %s reported as throttled", id.Hex())
		}
	}
	if !found {
		t.Fatalf("exhausted endpoint %s not reported as throttled", exhausted.Hex())
	}
}

func TestMongoRateLimiterIndependentEndpoints(t *testing.T) {
	coll := newMongoRateLimiterTestDB(t)
	rl := newMongoRateLimiter(coll, nil)
	a := bson.NewObjectID()
	b := bson.NewObjectID()
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		rl.allow(ctx, a, 3)
	}
	if ok, _ := rl.allow(ctx, a, 3); ok {
		t.Fatal("A should be exhausted")
	}
	if ok, _ := rl.allow(ctx, b, 3); !ok {
		t.Fatal("B should have its own capacity")
	}
}

// TestMongoRateLimiterFallsBackToLocalOnMongoError verifies the fail-open
// contract: when MongoDB is unavailable, allow() falls back to a
// process-local token bucket and returns a decision without propagating
// the error.
func TestMongoRateLimiterFallsBackToLocalOnMongoError(t *testing.T) {
	uri := os.Getenv("MONGODB_TEST_URI")
	if uri == "" {
		t.Skip("set MONGODB_TEST_URI to run MongoDB rate limiter tests")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(uri))
	if err != nil {
		t.Fatalf("connect mongo: %v", err)
	}

	// Disconnect immediately so every operation on the collection fails.
	if err := client.Disconnect(ctx); err != nil {
		t.Fatalf("disconnect mongo: %v", err)
	}

	coll := client.Database("relay_ratelimit_err_test").Collection(rateLimitsCollection)
	rl := newMongoRateLimiter(coll, nil)

	endpointID := bson.NewObjectID()

	// With MongoDB down, allow() uses the local fallback. rps=1 means the
	// first call consumes the single token and the second within the same
	// second is denied.
	allowed1, _ := rl.allow(context.Background(), endpointID, 1)
	if !allowed1 {
		t.Fatal("first allow after Mongo disconnect should be allowed via local fallback")
	}

	allowed2, retryAfter := rl.allow(context.Background(), endpointID, 1)
	if allowed2 {
		t.Fatal("second allow within the same second should be denied via local fallback")
	}
	if retryAfter <= 0 {
		t.Fatalf("retryAfter = %v; want positive", retryAfter)
	}
}
