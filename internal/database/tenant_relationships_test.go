package database

import (
	"context"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

func TestInspectLegacyTenantBackfillBlocksCrossTenantRelationships(t *testing.T) {
	db := newTenantBackfillTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	eventLegacy := bson.NewObjectID()
	eventOther := bson.NewObjectID()
	endpointLegacy := bson.NewObjectID()
	endpointOther := bson.NewObjectID()

	events := []any{
		bson.M{"_id": eventLegacy, "tenant_id": "tenant-acme"},
		bson.M{"_id": eventOther, "tenant_id": "tenant-other"},
	}
	if _, err := db.Collection("events").InsertMany(ctx, events); err != nil {
		t.Fatalf("insert events: %v", err)
	}

	endpoints := []any{
		bson.M{"_id": endpointLegacy, "tenant_id": "tenant-acme"},
		bson.M{"_id": endpointOther, "tenant_id": "tenant-other"},
	}
	if _, err := db.Collection("endpoints").InsertMany(ctx, endpoints); err != nil {
		t.Fatalf("insert endpoints: %v", err)
	}

	deliveries := []any{
		bson.M{
			"_id": bson.NewObjectID(), "tenant_id": "tenant-acme",
			"event_id": eventOther, "endpoint_id": endpointLegacy,
		},
		bson.M{
			"_id": bson.NewObjectID(), "tenant_id": "tenant-acme",
			"event_id": eventLegacy, "endpoint_id": endpointOther,
		},
	}
	if _, err := db.Collection("deliveries").InsertMany(ctx, deliveries); err != nil {
		t.Fatalf("insert deliveries: %v", err)
	}

	attempts := []any{
		// Historical event-level attempt: endpoint_id is intentionally absent.
		bson.M{
			"_id": bson.NewObjectID(), "tenant_id": "tenant-acme",
			"event_id": eventLegacy,
		},
		bson.M{
			"_id": bson.NewObjectID(), "tenant_id": "tenant-acme",
			"event_id": eventOther,
		},
		bson.M{
			"_id": bson.NewObjectID(), "tenant_id": "tenant-acme",
			"event_id": eventLegacy, "endpoint_id": endpointOther,
		},
	}
	if _, err := db.Collection("delivery_attempts").InsertMany(ctx, attempts); err != nil {
		t.Fatalf("insert delivery attempts: %v", err)
	}

	report, err := InspectLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("inspect migration: %v", err)
	}
	if report.SafeToApply {
		t.Fatalf("expected cross-tenant relationships to block migration: %+v", report)
	}
	if report.Complete {
		t.Fatalf("cross-tenant relationships must prevent COMPLETE status: %+v", report)
	}

	blockers := strings.Join(report.Blockers, "\n")
	for _, expected := range []string{
		"deliveries.event_id",
		"deliveries.endpoint_id",
		"delivery_attempts.event_id",
		"delivery_attempts.endpoint_id",
	} {
		if !strings.Contains(blockers, expected) {
			t.Errorf("expected relationship blocker for %q; got:\n%s", expected, blockers)
		}
	}
}

func TestInspectLegacyTenantBackfillAllowsHistoricalAttemptWithoutEndpointID(t *testing.T) {
	db := newTenantBackfillTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	eventID := bson.NewObjectID()
	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id": eventID, "tenant_id": "tenant-acme",
	}); err != nil {
		t.Fatalf("insert event: %v", err)
	}
	if _, err := db.Collection("delivery_attempts").InsertOne(ctx, bson.M{
		"_id":       bson.NewObjectID(),
		"tenant_id": "tenant-acme",
		"event_id":  eventID,
		// No endpoint_id: this is a supported historical schema shape.
	}); err != nil {
		t.Fatalf("insert historical attempt: %v", err)
	}

	report, err := InspectLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("inspect migration: %v", err)
	}
	if !report.SafeToApply || !report.Complete {
		t.Fatalf("historical attempt without endpoint_id should remain valid: %+v", report)
	}
}

func TestInspectLegacyTenantBackfillBlocksMissingRelationships(t *testing.T) {
	db := newTenantBackfillTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	eventID := bson.NewObjectID()
	endpointID := bson.NewObjectID()
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id": bson.NewObjectID(), "tenant_id": "tenant-acme",
		"event_id": eventID, "endpoint_id": endpointID,
	}); err != nil {
		t.Fatalf("insert delivery with missing references: %v", err)
	}
	if _, err := db.Collection("delivery_attempts").InsertOne(ctx, bson.M{
		"_id": bson.NewObjectID(), "tenant_id": "tenant-acme",
		"event_id": eventID, "endpoint_id": endpointID,
	}); err != nil {
		t.Fatalf("insert attempt with missing references: %v", err)
	}

	report, err := InspectLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("inspect migration: %v", err)
	}
	if report.SafeToApply || report.Complete {
		t.Fatalf("missing references must block migration: %+v", report)
	}
	blockers := strings.Join(report.Blockers, "\n")
	for _, expected := range []string{
		"deliveries.event_id references 1 missing",
		"deliveries.endpoint_id references 1 missing",
		"delivery_attempts.event_id references 1 missing",
		"delivery_attempts.endpoint_id references 1 missing",
	} {
		if !strings.Contains(blockers, expected) {
			t.Errorf("expected missing-reference blocker %q; got:\n%s", expected, blockers)
		}
	}
}
