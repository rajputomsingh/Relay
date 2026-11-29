package database

import (
	"context"
	"fmt"
	"strings"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

// BackfillLegacyTenant assigns legacyTenant to documents that do not yet
// have a usable tenant_id.
//
// This migration is intended for deployments that previously operated as
// a single tenant. It must not be used to assign ownership in a database
// that already contains data belonging to multiple tenants.
//
// The operation is idempotent: documents with a non-empty tenant_id are
// left unchanged.
func BackfillLegacyTenant(
	ctx context.Context,
	db *mongo.Database,
	legacyTenant string,
) error {
	if db == nil {
		return fmt.Errorf("backfill: database is required")
	}

	legacyTenant = strings.TrimSpace(legacyTenant)
	if legacyTenant == "" {
		return fmt.Errorf("backfill: legacy tenant ID is required")
	}

	collections := []string{
		"events",
		"endpoints",
		"deliveries",
		"delivery_attempts",
	}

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
	update := bson.M{
		"$set": bson.M{
			"tenant_id": legacyTenant,
		},
	}

	for _, collectionName := range collections {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf(
				"backfill %s: context cancelled: %w",
				collectionName,
				err,
			)
		}

		_, err := db.Collection(collectionName).UpdateMany(
			ctx,
			filter,
			update,
		)
		if err != nil {
			return fmt.Errorf(
				"backfill %s: %w",
				collectionName,
				err,
			)
		}
	}

	return nil
}
