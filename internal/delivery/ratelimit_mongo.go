package delivery

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// rateLimitsCollection is the MongoDB collection storing per-endpoint
// token buckets for cluster-wide rate limiting.
const rateLimitsCollection = "rate_limits"

// mongoRateLimiter coordinates per-endpoint token buckets across Relay
// instances via MongoDB. Each endpoint's bucket is one document in the
// rate_limits collection, keyed by endpoint_id.
//
// Refill and consume happen in a single findOneAndUpdate using an
// aggregation pipeline (requires MongoDB 5.0+; Relay targets 7.0), so
// concurrent instances cannot independently consume the full capacity.
//
// On MongoDB errors the limiter falls back to a process-local bucket
// and logs a warning. This is fail-open: during a database outage each
// instance applies its own limit, so the aggregate rate may temporarily
// exceed the configured endpoint rate.
type mongoRateLimiter struct {
	coll     *mongo.Collection
	fallback *localRateLimiter
	logger   *slog.Logger
}

// newMongoRateLimiter returns a MongoDB-backed rate limiter.
func newMongoRateLimiter(coll *mongo.Collection, logger *slog.Logger) *mongoRateLimiter {
	if logger == nil {
		logger = slog.Default()
	}
	return &mongoRateLimiter{
		coll:     coll,
		fallback: newLocalRateLimiter(),
		logger:   logger,
	}
}

// allow atomically refills the endpoint's bucket, decrements one token
// if available, and reports the decision. rps <= 0 means unlimited
// (the bucket is deleted and the call always succeeds).
func (r *mongoRateLimiter) allow(
	ctx context.Context,
	endpointID bson.ObjectID,
	rps int,
) (bool, time.Duration) {
	if rps <= 0 {
		// Unlimited: remove any bucket so a later rps change starts fresh.
		if _, err := r.coll.DeleteOne(ctx, bson.M{"_id": endpointID}); err != nil {
			r.logMongoError("delete unlimited bucket", endpointID, err)
		}
		return true, 0
	}

	now := time.Now().UTC()
	capacity := float64(rps)

	pipeline := mongo.Pipeline{
		{{Key: "$set", Value: bson.M{
			"tokens": bson.M{
				"$min": bson.A{
					capacity,
					bson.M{"$add": bson.A{
						bson.M{"$ifNull": bson.A{"$tokens", capacity}},
						bson.M{"$multiply": bson.A{
							bson.M{"$divide": bson.A{
								bson.M{"$subtract": bson.A{
									now,
									bson.M{"$ifNull": bson.A{"$last_refill", now}},
								}},
								1000,
							}},
							float64(rps),
						}},
					}},
				},
			},
			"capacity":    capacity,
			"rps":         float64(rps),
			"last_refill": now,
			"updated_at":  now,
		}}},
		{{Key: "$set", Value: bson.M{
			// _granted records whether we actually consumed a token;
			// tokens is decremented only when at least one is available.
			"_granted": bson.M{"$gte": bson.A{"$tokens", 1}},
			"tokens": bson.M{
				"$cond": bson.A{
					bson.M{"$gte": bson.A{"$tokens", 1}},
					bson.M{"$subtract": bson.A{"$tokens", 1}},
					"$tokens",
				},
			},
		}}},
	}

	opts := options.FindOneAndUpdate().
		SetUpsert(true).
		SetReturnDocument(options.After)

	var doc struct {
		Tokens  float64 `bson:"tokens"`
		Granted bool    `bson:"_granted"`
	}
	err := r.coll.FindOneAndUpdate(
		ctx,
		bson.M{"_id": endpointID},
		pipeline,
		opts,
	).Decode(&doc)
	if err != nil {
		// MongoDB unavailable — fail open with the local limiter.
		r.logMongoError("allow", endpointID, err)
		return r.fallback.allow(ctx, endpointID, rps)
	}

	if doc.Granted {
		return true, 0
	}

	// Compute the wait until one token is available.
	deficit := 1.0 - doc.Tokens
	wait := time.Duration(math.Ceil((deficit / float64(rps)) * float64(time.Second)))
	if wait <= 0 {
		wait = time.Millisecond
	}
	return false, wait
}

// throttledEndpoints returns the IDs of endpoints whose buckets, after
// projecting elapsed refill, currently hold less than one token.
// A MongoDB error returns nil (no throttling) so claim() proceeds; the
// subsequent allow() call still enforces the limit.
func (r *mongoRateLimiter) throttledEndpoints(ctx context.Context) []bson.ObjectID {
	now := time.Now().UTC()

	// Projected tokens = min(capacity, tokens + (now - last_refill) * rps).
	// Select documents where projected tokens < 1.
	filter := bson.M{
		"$expr": bson.M{
			"$lt": bson.A{
				bson.M{"$min": bson.A{
					"$capacity",
					bson.M{"$add": bson.A{
						"$tokens",
						bson.M{"$multiply": bson.A{
							bson.M{"$divide": bson.A{
								bson.M{"$subtract": bson.A{now, "$last_refill"}},
								1000,
							}},
							"$rps",
						}},
					}},
				}},
				1,
			},
		},
	}

	cursor, err := r.coll.Find(ctx, filter, options.Find().SetProjection(bson.M{"_id": 1}))
	if err != nil {
		r.logger.Warn("rate limiter throttledEndpoints query failed",
			"error", err)
		return nil
	}
	defer func() {
		_ = cursor.Close(ctx)
	}()

	var ids []bson.ObjectID
	for cursor.Next(ctx) {
		var d struct {
			ID bson.ObjectID `bson:"_id"`
		}
		if err := cursor.Decode(&d); err != nil {
			continue
		}
		ids = append(ids, d.ID)
	}
	if err := cursor.Err(); err != nil {
		r.logger.Warn("rate limiter throttledEndpoints cursor error",
			"error", err)
		return nil
	}
	return ids
}

// logMongoError records a MongoDB failure. The caller is responsible for
// the fail-open fallback.
func (r *mongoRateLimiter) logMongoError(op string, endpointID bson.ObjectID, err error) {
	if errors.Is(err, mongo.ErrNoDocuments) {
		return
	}
	r.logger.Warn("rate limiter mongo error; using local fallback",
		"op", op,
		"endpoint_id", endpointID.Hex(),
		"error", err)
}

// ensure mongoRateLimiter satisfies rateLimiter at compile time.
var _ rateLimiter = (*mongoRateLimiter)(nil)
