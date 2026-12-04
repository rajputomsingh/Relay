package database

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

var legacyTenantCollections = []string{
	"events",
	"endpoints",
	"deliveries",
	"delivery_attempts",
}

// LegacyTenantCollectionReport describes the tenant ownership state of one
// collection without changing any documents.
type LegacyTenantCollectionReport struct {
	Collection string
	Total      int64
	Owned      int64
	Unowned    int64
	Invalid    int64
	TenantIDs  []string
}

// LegacyTenantBackfillReport is returned by the plan, apply, and verify APIs.
type LegacyTenantBackfillReport struct {
	TenantID    string
	Collections []LegacyTenantCollectionReport
	SafeToApply bool
	Complete    bool
	Blockers    []string
}

// InspectLegacyTenantBackfill performs a read-only inspection of the four
// collections participating in tenant ownership. Existing tenant IDs are
// never modified. Unowned records are only considered safe to backfill when
// the database does not show evidence of another tenant and no malformed
// tenant_id values are present.
func InspectLegacyTenantBackfill(
	ctx context.Context,
	db *mongo.Database,
	legacyTenant string,
) (LegacyTenantBackfillReport, error) {
	if db == nil {
		return LegacyTenantBackfillReport{}, fmt.Errorf("tenant backfill: database is required")
	}

	legacyTenant = strings.TrimSpace(legacyTenant)
	if legacyTenant == "" {
		return LegacyTenantBackfillReport{}, fmt.Errorf("tenant backfill: tenant ID is required")
	}

	report := LegacyTenantBackfillReport{
		TenantID:    legacyTenant,
		SafeToApply: true,
		Complete:    true,
	}
	observedTenants := make(map[string]struct{})
	var totalUnowned int64
	var totalInvalid int64

	for _, collectionName := range legacyTenantCollections {
		if err := ctx.Err(); err != nil {
			return LegacyTenantBackfillReport{}, fmt.Errorf(
				"inspect %s: %w", collectionName, err,
			)
		}

		collection := db.Collection(collectionName)
		total, err := collection.CountDocuments(ctx, bson.D{})
		if err != nil {
			return LegacyTenantBackfillReport{}, fmt.Errorf(
				"count documents in %s: %w", collectionName, err,
			)
		}

		owned, err := collection.CountDocuments(ctx, validTenantIDFilter())
		if err != nil {
			return LegacyTenantBackfillReport{}, fmt.Errorf(
				"count tenant-owned documents in %s: %w", collectionName, err,
			)
		}

		unowned, err := collection.CountDocuments(ctx, unownedTenantIDFilter())
		if err != nil {
			return LegacyTenantBackfillReport{}, fmt.Errorf(
				"count unowned documents in %s: %w", collectionName, err,
			)
		}

		invalid := total - owned - unowned
		if invalid < 0 {
			return LegacyTenantBackfillReport{}, fmt.Errorf(
				"inspect %s: inconsistent ownership counts", collectionName,
			)
		}

		distinctResult := collection.Distinct(
			ctx,
			"tenant_id",
			validTenantIDFilter(),
		)

		if err := distinctResult.Err(); err != nil {
			return LegacyTenantBackfillReport{}, fmt.Errorf(
				"list tenant IDs in %s: %w",
				collectionName,
				err,
			)
		}

		var values []any
		if err := distinctResult.Decode(&values); err != nil {
			return LegacyTenantBackfillReport{}, fmt.Errorf(
				"decode tenant IDs in %s: %w",
				collectionName,
				err,
			)
		}

		tenantIDs := make([]string, 0, len(values))
		for _, value := range values {
			tenantID, ok := value.(string)
			if !ok {
				// The type filter should make this unreachable. Fail closed if
				// the driver or server returns an unexpected value.
				invalid++
				continue
			}
			tenantIDs = append(tenantIDs, tenantID)
			observedTenants[tenantID] = struct{}{}
		}
		sort.Strings(tenantIDs)

		for _, tenantID := range tenantIDs {
			if strings.TrimSpace(tenantID) != tenantID {
				report.Blockers = append(report.Blockers, fmt.Sprintf(
					"%s contains a tenant_id with leading or trailing whitespace", collectionName,
				))
			}
		}

		report.Collections = append(report.Collections, LegacyTenantCollectionReport{
			Collection: collectionName,
			Total:      total,
			Owned:      owned,
			Unowned:    unowned,
			Invalid:    invalid,
			TenantIDs:  tenantIDs,
		})
		totalUnowned += unowned
		totalInvalid += invalid
	}

	relationshipBlockers, err := inspectLegacyTenantRelationships(ctx, db, legacyTenant)
	if err != nil {
		return LegacyTenantBackfillReport{}, fmt.Errorf(
			"inspect tenant relationships: %w", err,
		)
	}
	report.Blockers = append(report.Blockers, relationshipBlockers...)

	if totalInvalid > 0 {
		report.Blockers = append(report.Blockers, fmt.Sprintf(
			"%d documents contain a malformed tenant_id value; resolve these manually before migration",
			totalInvalid,
		))
	}

	if totalUnowned > 0 {
		var otherTenants []string
		for tenantID := range observedTenants {
			if tenantID != legacyTenant {
				otherTenants = append(otherTenants, tenantID)
			}
		}
		sort.Strings(otherTenants)
		if len(otherTenants) > 0 {
			report.Blockers = append(report.Blockers, fmt.Sprintf(
				"unowned records coexist with records owned by other tenant(s) %s; ownership cannot be inferred safely",
				strings.Join(otherTenants, ", "),
			))
		}
	}

	report.SafeToApply = len(report.Blockers) == 0
	report.Complete = totalUnowned == 0 && totalInvalid == 0 && len(report.Blockers) == 0
	return report, nil
}

// ApplyLegacyTenantBackfill assigns legacyTenant only to documents whose
// tenant_id is absent, null, or a blank string. It refuses ambiguous or
// malformed data. The operation is resumable: a failed run can be repeated,
// because already-populated tenant IDs are not overwritten.
func ApplyLegacyTenantBackfill(
	ctx context.Context,
	db *mongo.Database,
	legacyTenant string,
) (LegacyTenantBackfillReport, error) {
	report, err := InspectLegacyTenantBackfill(ctx, db, legacyTenant)
	if err != nil {
		return LegacyTenantBackfillReport{}, err
	}
	if !report.SafeToApply {
		return report, fmt.Errorf(
			"tenant backfill is blocked by preflight checks; inspect the report and resolve the blockers",
		)
	}
	if report.Complete {
		return report, nil
	}

	for _, collectionName := range legacyTenantCollections {
		if err := ctx.Err(); err != nil {
			refreshed, refreshErr := inspectLegacyTenantBackfillAfterFailure(db, report.TenantID)
			if refreshErr != nil {
				return report, fmt.Errorf(
					"backfill %s: %w; refresh migration report: %v",
					collectionName,
					err,
					refreshErr,
				)
			}
			return refreshed, fmt.Errorf("backfill %s: %w", collectionName, err)
		}

		_, err := db.Collection(collectionName).UpdateMany(
			ctx,
			unownedTenantIDFilter(),
			bson.M{"$set": bson.M{"tenant_id": report.TenantID}},
		)
		if err != nil {
			refreshed, refreshErr := inspectLegacyTenantBackfillAfterFailure(db, report.TenantID)
			if refreshErr != nil {
				return report, fmt.Errorf(
					"backfill %s: %w; refresh migration report: %v",
					collectionName,
					err,
					refreshErr,
				)
			}
			return refreshed, fmt.Errorf("backfill %s: %w", collectionName, err)
		}
	}

	verified, err := InspectLegacyTenantBackfill(ctx, db, report.TenantID)
	if err != nil {
		refreshed, refreshErr := inspectLegacyTenantBackfillAfterFailure(db, report.TenantID)
		if refreshErr != nil {
			return report, fmt.Errorf(
				"verify tenant backfill after apply: %w; refresh migration report: %v",
				err,
				refreshErr,
			)
		}
		return refreshed, fmt.Errorf("verify tenant backfill after apply: %w", err)
	}
	if !verified.Complete {
		return verified, fmt.Errorf(
			"tenant backfill did not complete: one or more documents remain unowned or malformed",
		)
	}
	return verified, nil
}

// BackfillLegacyTenant is kept as a compatibility wrapper for callers that
// only need an error result. New operator tooling should use
// InspectLegacyTenantBackfill and ApplyLegacyTenantBackfill to expose status.
func BackfillLegacyTenant(
	ctx context.Context,
	db *mongo.Database,
	legacyTenant string,
) error {
	_, err := ApplyLegacyTenantBackfill(ctx, db, legacyTenant)
	return err
}

// inspectLegacyTenantBackfillAfterFailure uses an independent, bounded context
// so a cancelled migration can still report the database state reached before
// the cancellation. The caller retains the original migration error.
func inspectLegacyTenantBackfillAfterFailure(
	db *mongo.Database,
	legacyTenant string,
) (LegacyTenantBackfillReport, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return InspectLegacyTenantBackfill(ctx, db, legacyTenant)
}

func validTenantIDFilter() bson.M {
	return bson.M{
		"$and": bson.A{
			bson.M{"tenant_id": bson.M{"$regex": "\\S"}},
			bson.M{
				"$expr": bson.M{
					"$eq": bson.A{bson.M{"$type": "$tenant_id"}, "string"},
				},
			},
		},
	}
}

func unownedTenantIDFilter() bson.M {
	return bson.M{
		"$or": bson.A{
			bson.M{"tenant_id": bson.M{"$exists": false}},
			bson.M{"tenant_id": nil},
			bson.M{
				"$and": bson.A{
					bson.M{"tenant_id": bson.M{"$regex": "^\\s*$"}},
					bson.M{
						"$expr": bson.M{
							"$eq": bson.A{bson.M{"$type": "$tenant_id"}, "string"},
						},
					},
				},
			},
		},
	}
}
