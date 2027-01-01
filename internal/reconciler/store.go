package reconciler

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// Store handles the database operations required by the reconciler.
type Store struct {
	eventsCol     *mongo.Collection
	deliveriesCol *mongo.Collection
}

// NewStore creates a new reconciler store.
func NewStore(db *mongo.Database) *Store {
	return &Store{
		eventsCol:     db.Collection("events"),
		deliveriesCol: db.Collection("deliveries"),
	}
}

// validTenantFilter matches only non-empty, non-whitespace tenant IDs.
func validTenantFilter() bson.M {
	return bson.M{
		"$type":  "string",
		"$regex": "\\S",
	}
}

// EventRecord represents the minimal event data needed by the reconciler.
type EventRecord struct {
	Traceparent bson.RawValue `bson:"traceparent"`
	ID          bson.ObjectID `bson:"_id"`
	TenantID    string        `bson:"tenant_id"`
	Source      string        `bson:"source"`
	EventType   string        `bson:"event_type"`
}

// FindOrphanedEvents returns old events with no deliveries
// and no fan-out metadata recorded.
func (s *Store) FindOrphanedEvents(
	ctx context.Context,
	threshold time.Time,
) ([]EventRecord, error) {
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"received_at":   bson.M{"$lt": threshold},
			"fanout_status": bson.M{"$exists": false},
			"tenant_id":     validTenantFilter(),
		}}},
		bson.D{{Key: "$lookup", Value: bson.M{
			"from": "deliveries",
			"let": bson.M{
				"eventID":  "$_id",
				"tenantID": "$tenant_id",
			},
			"pipeline": mongo.Pipeline{
				bson.D{{Key: "$match", Value: bson.M{
					"$expr": bson.M{"$and": bson.A{
						bson.M{"$eq": bson.A{"$event_id", "$$eventID"}},
						bson.M{"$eq": bson.A{"$tenant_id", "$$tenantID"}},
					}},
				}}},
			},
			"as": "matching_deliveries",
		}}},
		bson.D{{Key: "$match", Value: bson.M{
			"matching_deliveries": bson.M{"$size": 0},
		}}},
		bson.D{{Key: "$project", Value: bson.M{
			"_id":         1,
			"source":      1,
			"event_type":  1,
			"traceparent": 1,
			"tenant_id":   1,
		}}},
	}

	cursor, err := s.eventsCol.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate orphaned events: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			slog.Warn("failed to close orphaned events cursor", "error", err)
		}
	}()

	var events []EventRecord
	if err := cursor.All(ctx, &events); err != nil {
		return nil, fmt.Errorf("decode orphaned events: %w", err)
	}

	return events, nil
}

// FindIncompleteFanout returns events whose fan-out is incomplete:
//   - fanout_status == "incomplete"
//   - fanout_status == "in_progress" and received_at is older than threshold
func (s *Store) FindIncompleteFanout(
	ctx context.Context,
	threshold time.Time,
) ([]EventRecord, error) {
	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"tenant_id": validTenantFilter(),
			"$or": bson.A{
				bson.M{"fanout_status": "incomplete"},
				bson.M{
					"fanout_status": "in_progress",
					"received_at":   bson.M{"$lt": threshold},
				},
			},
		}}},
		bson.D{{Key: "$project", Value: bson.M{
			"_id":         1,
			"source":      1,
			"event_type":  1,
			"traceparent": 1,
			"tenant_id":   1,
		}}},
	}

	cursor, err := s.eventsCol.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate incomplete fanout events: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			slog.Warn("failed to close incomplete fanout events cursor", "error", err)
		}
	}()

	var events []EventRecord
	if err := cursor.All(ctx, &events); err != nil {
		return nil, fmt.Errorf("decode incomplete fanout events: %w", err)
	}

	return events, nil
}

// ResetExpiredLeases resets expired processing deliveries to pending.
//
// The reconciler is a system-level worker and intentionally processes
// eligible deliveries across tenants. Records without a valid tenant ID
// are excluded.
func (s *Store) ResetExpiredLeases(
	ctx context.Context,
	now time.Time,
) (int64, error) {
	filter := bson.M{
		"tenant_id":   validTenantFilter(),
		"status":      "processing",
		"lease_until": bson.M{"$lte": now},
	}

	update := bson.M{
		"$set": bson.M{
			"status":     "pending",
			"updated_at": now,
		},
		"$unset": bson.M{
			"lease_token": "",
			"lease_until": "",
		},
	}

	result, err := s.deliveriesCol.UpdateMany(ctx, filter, update)
	if err != nil {
		return 0, fmt.Errorf("reset expired leases: %w", err)
	}

	return result.ModifiedCount, nil
}

// FindStaleParentStates returns events whose delivery_status disagrees
// with their child delivery states.
func (s *Store) FindStaleParentStates(
	ctx context.Context,
	now time.Time,
) ([]EventRecord, error) {
	cutoff := now.Add(-time.Minute)

	pipeline := mongo.Pipeline{
		bson.D{{Key: "$match", Value: bson.M{
			"received_at":     bson.M{"$lt": cutoff},
			"delivery_status": bson.M{"$nin": []string{"disabled", "no_destination"}},
			"fanout_status":   "completed",
			"tenant_id":       validTenantFilter(),
		}}},
		bson.D{{Key: "$lookup", Value: bson.M{
			"from": "deliveries",
			"let": bson.M{
				"eventID":  "$_id",
				"tenantID": "$tenant_id",
			},
			"pipeline": mongo.Pipeline{
				bson.D{{Key: "$match", Value: bson.M{
					"$expr": bson.M{"$and": bson.A{
						bson.M{"$eq": bson.A{"$event_id", "$$eventID"}},
						bson.M{"$eq": bson.A{"$tenant_id", "$$tenantID"}},
					}},
				}}},
			},
			"as": "children",
		}}},
		bson.D{{Key: "$addFields", Value: bson.M{
			"delivered": bson.M{"$size": bson.M{"$filter": bson.M{
				"input": "$children",
				"as":    "c",
				"cond":  bson.M{"$eq": bson.A{"$$c.status", "delivered"}},
			}}},
			"failed": bson.M{"$size": bson.M{"$filter": bson.M{
				"input": "$children",
				"as":    "c",
				"cond":  bson.M{"$eq": bson.A{"$$c.status", "failed"}},
			}}},
			"pendingOrProcessing": bson.M{"$size": bson.M{"$filter": bson.M{
				"input": "$children",
				"as":    "c",
				"cond": bson.M{"$in": bson.A{
					"$$c.status",
					bson.A{"pending", "processing"},
				}},
			}}},
			"total": bson.M{"$size": "$children"},
		}}},
		bson.D{{Key: "$match", Value: bson.M{
			"pendingOrProcessing": 0,
			"total":               bson.M{"$gt": 0},
			"$expr": bson.M{"$or": bson.A{
				bson.M{"$in": bson.A{
					"$delivery_status",
					bson.A{"pending", "processing", "managed"},
				}},
				bson.M{"$and": bson.A{
					bson.M{"$eq": bson.A{"$delivery_status", "delivered"}},
					bson.M{"$gt": bson.A{"$failed", 0}},
				}},
				bson.M{"$and": bson.A{
					bson.M{"$eq": bson.A{"$delivery_status", "failed"}},
					bson.M{"$eq": bson.A{"$failed", 0}},
				}},
			}},
		}}},
		bson.D{{Key: "$project", Value: bson.M{
			"_id":         1,
			"traceparent": 1,
			"tenant_id":   1,
		}}},
	}

	cursor, err := s.eventsCol.Aggregate(ctx, pipeline)
	if err != nil {
		return nil, fmt.Errorf("aggregate stale parent states: %w", err)
	}
	defer func() {
		if err := cursor.Close(ctx); err != nil {
			slog.Warn("failed to close stale parent states cursor", "error", err)
		}
	}()

	var records []EventRecord
	for cursor.Next(ctx) {
		var row EventRecord
		if err := cursor.Decode(&row); err != nil {
			return nil, fmt.Errorf("decode stale parent: %w", err)
		}
		records = append(records, row)
	}

	if err := cursor.Err(); err != nil {
		return nil, fmt.Errorf("iterate stale parent states: %w", err)
	}

	return records, nil
}
