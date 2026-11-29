package database

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// RequiredIndexes names every index that production code relies on.
// VerifyIndexes uses this map to detect missing indexes.
var RequiredIndexes = map[string][]string{
	"endpoints": {
		"uniq_endpoint_tenant_name",
		"idx_endpoint_enabled",
		"idx_endpoint_tenant_enabled",
	},
	"events": {
		"idx_event_tenant_received",
		"uniq_event_tenant_idempotency",
	},
	"deliveries": {
		"uniq_delivery_event_endpoint",
		"idx_delivery_due",
		"idx_delivery_lease",
		"idx_delivery_endpoint_status",
		"idx_delivery_endpoint_status_updated",
		"idx_delivery_event",
		"idx_delivery_tenant_endpoint_status",
		"idx_delivery_tenant_event",
	},
	"delivery_attempts": {
		"idx_attempts_endpoint_started",
		"idx_attempts_event_endpoint_started",
	},
}

// EnsureMultiEndpointIndexes creates the indexes required by the
// endpoints, events, deliveries, and delivery_attempts collections.
//
// Important migration ordering:
//
//  1. Backfill legacy tenant_id fields.
//  2. Resolve any duplicate endpoint names within the same tenant.
//  3. Resolve any duplicate event idempotency keys within the same tenant.
//  4. Run this function.
//
// The old global endpoint-name index is removed only after the new
// tenant-scoped unique index has been created successfully.
func EnsureMultiEndpointIndexes(
	ctx context.Context,
	db *mongo.Database,
) error {
	if db == nil {
		return fmt.Errorf("ensure indexes: database is required")
	}

	endpoints := db.Collection("endpoints")
	events := db.Collection("events")
	deliveries := db.Collection("deliveries")
	attempts := db.Collection("delivery_attempts")

	// Do not create tenant-scoped unique indexes while legacy documents
	// still have missing tenant IDs. Run BackfillLegacyTenant first.
	if err := requireTenantIDs(ctx, endpoints); err != nil {
		return fmt.Errorf("endpoint tenant migration required: %w", err)
	}

	if err := requireTenantIDs(ctx, events); err != nil {
		return fmt.Errorf("event tenant migration required: %w", err)
	}
	if err := requireTenantIDs(ctx, deliveries); err != nil {
		return fmt.Errorf("delivery tenant migration required: %w", err)
	}

	if err := requireTenantIDs(ctx, attempts); err != nil {
		return fmt.Errorf("delivery attempt tenant migration required: %w", err)
	}

	endpointIndexes := []mongo.IndexModel{
		{
			Keys: bson.D{
				{Key: "tenant_id", Value: 1},
				{Key: "name", Value: 1},
			},
			Options: options.Index().
				SetUnique(true).
				SetName("uniq_endpoint_tenant_name"),
		},
		{
			Keys: bson.D{
				{Key: "enabled", Value: 1},
			},
			Options: options.Index().
				SetName("idx_endpoint_enabled"),
		},
		{
			Keys: bson.D{
				{Key: "tenant_id", Value: 1},
				{Key: "enabled", Value: 1},
			},
			Options: options.Index().
				SetName("idx_endpoint_tenant_enabled"),
		},
	}

	eventIndexes := []mongo.IndexModel{
		{
			Keys: bson.D{
				{Key: "tenant_id", Value: 1},
				{Key: "received_at", Value: -1},
			},
			Options: options.Index().
				SetName("idx_event_tenant_received"),
		},
		{
			Keys: bson.D{
				{Key: "tenant_id", Value: 1},
				{Key: "idempotency_key", Value: 1},
			},
			Options: options.Index().
				SetUnique(true).
				SetName("uniq_event_tenant_idempotency").
				SetPartialFilterExpression(bson.M{
					"idempotency_key": bson.M{
						"$type": "string",
						"$gt":   "",
					},
				}),
		},
	}

	deliveryIndexes := []mongo.IndexModel{
		{
			Keys: bson.D{
				{Key: "event_id", Value: 1},
				{Key: "endpoint_id", Value: 1},
			},
			Options: options.Index().
				SetUnique(true).
				SetName("uniq_delivery_event_endpoint"),
		},
		{
			Keys: bson.D{
				{Key: "status", Value: 1},
				{Key: "next_attempt_at", Value: 1},
			},
			Options: options.Index().
				SetName("idx_delivery_due"),
		},
		{
			Keys: bson.D{
				{Key: "status", Value: 1},
				{Key: "lease_until", Value: 1},
			},
			Options: options.Index().
				SetName("idx_delivery_lease"),
		},
		{
			Keys: bson.D{
				{Key: "endpoint_id", Value: 1},
				{Key: "status", Value: 1},
			},
			Options: options.Index().
				SetName("idx_delivery_endpoint_status"),
		},
		{
			Keys: bson.D{
				{Key: "endpoint_id", Value: 1},
				{Key: "status", Value: 1},
				{Key: "updated_at", Value: -1},
				{Key: "_id", Value: -1},
			},
			Options: options.Index().
				SetName("idx_delivery_endpoint_status_updated"),
		},
		{
			Keys: bson.D{
				{Key: "event_id", Value: 1},
			},
			Options: options.Index().
				SetName("idx_delivery_event"),
		},
		{
			Keys: bson.D{
				{Key: "tenant_id", Value: 1},
				{Key: "endpoint_id", Value: 1},
				{Key: "status", Value: 1},
			},
			Options: options.Index().
				SetName("idx_delivery_tenant_endpoint_status"),
		},
		{
			Keys: bson.D{
				{Key: "tenant_id", Value: 1},
				{Key: "event_id", Value: 1},
			},
			Options: options.Index().
				SetName("idx_delivery_tenant_event"),
		},
	}

	attemptIndexes := []mongo.IndexModel{
		{
			Keys: bson.D{
				{Key: "endpoint_id", Value: 1},
				{Key: "started_at", Value: -1},
			},
			Options: options.Index().
				SetName("idx_attempts_endpoint_started"),
		},
		{
			Keys: bson.D{
				{Key: "event_id", Value: 1},
				{Key: "endpoint_id", Value: 1},
				{Key: "started_at", Value: -1},
			},
			Options: options.Index().
				SetName("idx_attempts_event_endpoint_started"),
		},
	}

	// Create the new tenant-scoped endpoint index before dropping
	// the old global unique index.
	if _, err := endpoints.Indexes().CreateMany(ctx, endpointIndexes); err != nil {
		return fmt.Errorf("create endpoint indexes: %w", err)
	}

	if _, err := events.Indexes().CreateMany(ctx, eventIndexes); err != nil {
		return fmt.Errorf("create event indexes: %w", err)
	}

	if _, err := deliveries.Indexes().CreateMany(ctx, deliveryIndexes); err != nil {
		return fmt.Errorf("create delivery indexes: %w", err)
	}

	if _, err := attempts.Indexes().CreateMany(ctx, attemptIndexes); err != nil {
		return fmt.Errorf("create attempt indexes: %w", err)
	}

	// The old global index prevents two different tenants from using
	// the same endpoint name. Remove it only after the replacement exists.
	if err := dropIndexIfExists(ctx, endpoints, "uniq_endpoint_name"); err != nil {
		return fmt.Errorf("remove legacy endpoint index: %w", err)
	}

	return nil
}

// requireTenantIDs prevents unique tenant-scoped indexes from being
// created against documents that have not completed tenant migration.
func requireTenantIDs(
	ctx context.Context,
	collection *mongo.Collection,
) error {
	filter := bson.M{
		"$nor": bson.A{
			bson.M{
				"tenant_id": bson.M{
					"$type":  "string",
					"$regex": "\\S",
				},
			},
		},
	}

	count, err := collection.CountDocuments(ctx, filter)
	if err != nil {
		return fmt.Errorf(
			"count documents without tenant_id in %s: %w",
			collection.Name(),
			err,
		)
	}

	if count > 0 {
		return fmt.Errorf(
			"%d documents in %s have missing or invalid tenant_id; run the appropriate tenant migration before ensuring indexes",
			count,
			collection.Name(),
		)
	}

	return nil
}

// dropIndexIfExists removes an index by name if it exists.
// It leaves the collection untouched when the index is already absent.
func dropIndexIfExists(
	ctx context.Context,
	collection *mongo.Collection,
	indexName string,
) error {
	cursor, err := collection.Indexes().List(ctx)
	if err != nil {
		return fmt.Errorf("list indexes for %s: %w", collection.Name(), err)
	}
	defer func() {
		_ = cursor.Close(ctx)
	}()

	found := false

	for cursor.Next(ctx) {
		var index bson.M
		if err := cursor.Decode(&index); err != nil {
			return fmt.Errorf("decode index for %s: %w", collection.Name(), err)
		}

		name, ok := index["name"].(string)
		if ok && name == indexName {
			found = true
			break
		}
	}

	if err := cursor.Err(); err != nil {
		return fmt.Errorf("iterate indexes for %s: %w", collection.Name(), err)
	}

	if !found {
		return nil
	}
	if err := collection.Indexes().DropOne(ctx, indexName); err != nil {
		return fmt.Errorf(
			"drop index %s from %s: %w",
			indexName,
			collection.Name(),
			err,
		)
	}
	return nil
}

// VerifyIndexes returns the required indexes that are missing from
// the database. It does not create or modify indexes.
func VerifyIndexes(
	ctx context.Context,
	db *mongo.Database,
) ([]string, error) {
	if db == nil {
		return nil, fmt.Errorf("verify indexes: database is required")
	}

	var missing []string

	for collectionName, required := range RequiredIndexes {
		cursor, err := db.Collection(collectionName).Indexes().List(ctx)
		if err != nil {
			return nil, fmt.Errorf(
				"list indexes for %s: %w",
				collectionName,
				err,
			)
		}

		existing := make(map[string]struct{})

		for cursor.Next(ctx) {
			var doc bson.M
			if err := cursor.Decode(&doc); err != nil {
				_ = cursor.Close(ctx)
				return nil, fmt.Errorf(
					"decode index for %s: %w",
					collectionName,
					err,
				)
			}

			if name, ok := doc["name"].(string); ok {
				existing[name] = struct{}{}
			}
		}

		if err := cursor.Err(); err != nil {
			_ = cursor.Close(ctx)
			return nil, fmt.Errorf(
				"iterate indexes for %s: %w",
				collectionName,
				err,
			)
		}

		_ = cursor.Close(ctx)

		for _, name := range required {
			if _, ok := existing[name]; !ok {
				missing = append(
					missing,
					fmt.Sprintf("%s.%s", collectionName, name),
				)
			}
		}
	}

	return missing, nil
}

// indexChecker adapts VerifyIndexes to the handlers.indexChecker
// interface without introducing a database-to-handler dependency.
type indexChecker struct {
	db *mongo.Database
}

// NewIndexChecker returns an object suitable for
// handlers.HealthHandler.WithIndexChecker.
func NewIndexChecker(db *mongo.Database) *indexChecker {
	return &indexChecker{db: db}
}

// MissingIndexes returns the names of required indexes that are missing.
// An empty result means index readiness has passed.
func (c *indexChecker) MissingIndexes(
	ctx context.Context,
) ([]string, error) {
	return VerifyIndexes(ctx, c.db)
}
