package database

import (
	"context"
	"fmt"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

type tenantRelationshipSpec struct {
	sourceCollection string
	sourceField      string
	targetCollection string
	optional         bool
}

type tenantRelationshipCounts struct {
	Missing    int64 `bson:"missing"`
	Mismatched int64 `bson:"mismatched"`
}

// inspectLegacyTenantRelationships checks the foreign-key-like relationships
// used by deliveries and delivery attempts. A missing tenant_id is treated as
// the requested legacy tenant because those documents are the records the
// migration will assign. Existing tenant IDs are compared as-is.
//
// delivery_attempts.endpoint_id is optional for compatibility with historical
// event-level attempts that predate endpoint-aware delivery.
func inspectLegacyTenantRelationships(
	ctx context.Context,
	db *mongo.Database,
	legacyTenant string,
) ([]string, error) {
	specs := []tenantRelationshipSpec{
		{
			sourceCollection: "deliveries",
			sourceField:      "event_id",
			targetCollection: "events",
		},
		{
			sourceCollection: "deliveries",
			sourceField:      "endpoint_id",
			targetCollection: "endpoints",
		},
		{
			sourceCollection: "delivery_attempts",
			sourceField:      "event_id",
			targetCollection: "events",
		},
		{
			sourceCollection: "delivery_attempts",
			sourceField:      "endpoint_id",
			targetCollection: "endpoints",
			optional:         true,
		},
	}

	var blockers []string
	for _, spec := range specs {
		counts, err := countTenantRelationshipViolations(ctx, db, spec, legacyTenant)
		if err != nil {
			return nil, fmt.Errorf(
				"validate %s.%s against %s: %w",
				spec.sourceCollection,
				spec.sourceField,
				spec.targetCollection,
				err,
			)
		}

		if counts.Missing > 0 {
			blockers = append(blockers, fmt.Sprintf(
				"%s.%s references %d missing or invalid %s record(s)",
				spec.sourceCollection,
				spec.sourceField,
				counts.Missing,
				spec.targetCollection,
			))
		}
		if counts.Mismatched > 0 {
			blockers = append(blockers, fmt.Sprintf(
				"%s.%s contains %d cross-tenant relationship(s) with %s",
				spec.sourceCollection,
				spec.sourceField,
				counts.Mismatched,
				spec.targetCollection,
			))
		}
	}

	return blockers, nil
}

func countTenantRelationshipViolations(
	ctx context.Context,
	db *mongo.Database,
	spec tenantRelationshipSpec,
	legacyTenant string,
) (tenantRelationshipCounts, error) {
	pipeline := mongo.Pipeline{}
	if spec.optional {
		pipeline = append(pipeline, bson.D{{
			Key: "$match",
			Value: bson.M{
				spec.sourceField: bson.M{"$exists": true, "$ne": nil},
			},
		}})
	}

	pipeline = append(pipeline,
		bson.D{{Key: "$lookup", Value: bson.D{
			{Key: "from", Value: spec.targetCollection},
			{Key: "localField", Value: spec.sourceField},
			{Key: "foreignField", Value: "_id"},
			{Key: "pipeline", Value: mongo.Pipeline{
				bson.D{{Key: "$project", Value: bson.M{"_id": 1, "tenant_id": 1}}},
			}},
			{Key: "as", Value: "_related"},
		}}},
		bson.D{{Key: "$set", Value: bson.M{
			"_relation_missing": bson.M{"$or": bson.A{
				bson.M{"$ne": bson.A{bson.M{"$type": "$" + spec.sourceField}, "objectId"}},
				bson.M{"$eq": bson.A{bson.M{"$size": "$_related"}, 0}},
			}},
			"_source_tenant":      effectiveTenantIDExpression("$tenant_id", legacyTenant),
			"_related_tenant_raw": bson.M{"$arrayElemAt": bson.A{"$_related.tenant_id", 0}},
		}}},
		bson.D{{Key: "$set", Value: bson.M{
			"_related_tenant": effectiveTenantIDExpression("$_related_tenant_raw", legacyTenant),
		}}},
		bson.D{{Key: "$match", Value: bson.M{
			"$or": bson.A{
				bson.M{"_relation_missing": true},
				bson.M{"$expr": bson.M{"$ne": bson.A{"$_source_tenant", "$_related_tenant"}}},
			},
		}}},
		bson.D{{Key: "$group", Value: bson.M{
			"_id":     nil,
			"missing": bson.M{"$sum": bson.M{"$cond": bson.A{"$_relation_missing", 1, 0}}},
			"mismatched": bson.M{"$sum": bson.M{"$cond": bson.A{
				bson.M{"$and": bson.A{
					bson.M{"$eq": bson.A{"$_relation_missing", false}},
					bson.M{"$ne": bson.A{"$_source_tenant", "$_related_tenant"}},
				}},
				1,
				0,
			}}},
		}}},
	)

	cursor, err := db.Collection(spec.sourceCollection).Aggregate(ctx, pipeline)
	if err != nil {
		return tenantRelationshipCounts{}, err
	}
	defer func() {
		_ = cursor.Close(ctx)
	}()

	var results []tenantRelationshipCounts
	if err := cursor.All(ctx, &results); err != nil {
		return tenantRelationshipCounts{}, err
	}
	if len(results) == 0 {
		return tenantRelationshipCounts{}, nil
	}
	return results[0], nil
}

// effectiveTenantIDExpression returns the persisted tenant ID when it is a
// non-blank string. Missing or blank IDs are treated as legacyTenant, matching
// the ownership assignment that ApplyLegacyTenantBackfill will perform.
func effectiveTenantIDExpression(value any, legacyTenant string) bson.M {
	return bson.M{"$cond": bson.A{
		bson.M{"$eq": bson.A{bson.M{"$type": value}, "string"}},
		bson.M{"$cond": bson.A{
			bson.M{"$ne": bson.A{bson.M{"$trim": bson.M{"input": value}}, ""}},
			value,
			legacyTenant,
		}},
		legacyTenant,
	}}
}
