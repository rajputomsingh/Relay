package database

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

func newTenantBackfillTestDB(t *testing.T) *mongo.Database {
	t.Helper()

	uri := os.Getenv("MONGODB_TEST_URI")
	if uri == "" {
		t.Skip("MONGODB_TEST_URI not set; skipping tenant migration integration test")
	}

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	client, err := mongo.Connect(options.Client().ApplyURI(uri).SetAppName("relay-tenant-backfill-test"))
	if err != nil {
		t.Fatalf("connect to test MongoDB: %v", err)
	}
	if err := client.Ping(ctx, readpref.Primary()); err != nil {
		_ = client.Disconnect(context.Background())
		t.Fatalf("ping test MongoDB: %v", err)
	}

	dbName := fmt.Sprintf("relay_tenant_backfill_test_%d", time.Now().UnixNano())
	db := client.Database(dbName)
	t.Cleanup(func() {
		cleanupCtx, cleanupCancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cleanupCancel()
		if err := db.Drop(cleanupCtx); err != nil {
			t.Errorf("drop test database: %v", err)
		}
		if err := client.Disconnect(cleanupCtx); err != nil {
			t.Errorf("disconnect test MongoDB: %v", err)
		}
	})
	return db
}

func TestApplyLegacyTenantBackfillIsResumableAndPreservesOwnedRecords(t *testing.T) {
	db := newTenantBackfillTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	eventID := bson.NewObjectID()
	endpointID := bson.NewObjectID()
	documents := map[string]bson.M{
		"events":            {"_id": eventID, "payload": "legacy"},
		"endpoints":         {"_id": endpointID, "payload": "legacy"},
		"deliveries":        {"_id": bson.NewObjectID(), "event_id": eventID, "endpoint_id": endpointID},
		"delivery_attempts": {"_id": bson.NewObjectID(), "event_id": eventID, "endpoint_id": endpointID},
	}
	for _, collectionName := range legacyTenantCollections {
		if _, err := db.Collection(collectionName).InsertOne(ctx, documents[collectionName]); err != nil {
			t.Fatalf("insert unowned document into %s: %v", collectionName, err)
		}
	}
	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id":       "owned-event",
		"tenant_id": "tenant-acme",
	}); err != nil {
		t.Fatalf("insert already-owned event: %v", err)
	}

	plan, err := InspectLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("inspect migration: %v", err)
	}
	if !plan.SafeToApply || plan.Complete {
		t.Fatalf("unexpected plan state: %+v", plan)
	}

	applied, err := ApplyLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("apply migration: %v", err)
	}
	if !applied.Complete {
		t.Fatalf("expected complete report, got: %+v", applied)
	}

	// A second apply must be a harmless no-op.
	repeated, err := ApplyLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("repeat migration: %v", err)
	}
	if !repeated.Complete {
		t.Fatalf("expected repeated migration to remain complete: %+v", repeated)
	}

	var owned bson.M
	if err := db.Collection("events").FindOne(ctx, bson.M{"_id": "owned-event"}).Decode(&owned); err != nil {
		t.Fatalf("read pre-owned event: %v", err)
	}
	if got := owned["tenant_id"]; got != "tenant-acme" {
		t.Fatalf("pre-owned tenant_id changed: got %v", got)
	}
	for _, collectionName := range legacyTenantCollections {
		var doc bson.M
		if err := db.Collection(collectionName).FindOne(ctx, bson.M{"_id": documents[collectionName]["_id"]}).Decode(&doc); err != nil {
			t.Fatalf("read backfilled document from %s: %v", collectionName, err)
		}
		if got := doc["tenant_id"]; got != "tenant-acme" {
			t.Fatalf("%s tenant_id = %v, want tenant-acme", collectionName, got)
		}
	}
}

func TestApplyLegacyTenantBackfillReturnsFreshReportAfterPartialFailure(t *testing.T) {
	db := newTenantBackfillTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	eventID := bson.NewObjectID()
	endpointID := bson.NewObjectID()
	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id": eventID, "payload": "legacy event",
	}); err != nil {
		t.Fatalf("insert legacy event: %v", err)
	}
	if _, err := db.Collection("endpoint_records").InsertOne(ctx, bson.M{
		"_id": endpointID, "payload": "legacy endpoint",
	}); err != nil {
		t.Fatalf("insert legacy endpoint: %v", err)
	}

	// A MongoDB view is readable by the preflight inspection but cannot be
	// updated. This makes the events update succeed and the endpoints update
	// fail deterministically, leaving a genuine partial migration state.
	if err := db.CreateView(ctx, "endpoints", "endpoint_records", mongo.Pipeline{}); err != nil {
		t.Fatalf("create read-only endpoints view: %v", err)
	}

	report, err := ApplyLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err == nil {
		t.Fatal("expected the endpoints update to fail against a read-only view")
	}
	if !strings.Contains(err.Error(), "backfill endpoints") {
		t.Fatalf("expected endpoints update error, got: %v", err)
	}
	if report.Complete {
		t.Fatalf("partial migration must not be reported complete: %+v", report)
	}
	if len(report.Collections) != len(legacyTenantCollections) {
		t.Fatalf("expected refreshed collection report for all collections, got: %+v", report.Collections)
	}

	if got := report.Collections[0]; got.Collection != "events" || got.Owned != 1 || got.Unowned != 0 {
		t.Fatalf("events report should reflect the successful first update; got: %+v", got)
	}
	if got := report.Collections[1]; got.Collection != "endpoints" || got.Owned != 0 || got.Unowned != 1 {
		t.Fatalf("endpoints report should reflect the failed second update; got: %+v", got)
	}
}

func TestApplyLegacyTenantBackfillResumesPartiallyMigratedDatabase(t *testing.T) {
	db := newTenantBackfillTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	eventID := bson.NewObjectID()
	endpointID := bson.NewObjectID()

	// Simulate an interrupted migration that completed the events collection
	// before stopping. The remaining collections still have legacy ownership.
	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id":       eventID,
		"tenant_id": "tenant-acme",
		"payload":   "event",
	}); err != nil {
		t.Fatalf("insert partially migrated event: %v", err)
	}
	if _, err := db.Collection("endpoints").InsertOne(ctx, bson.M{
		"_id":     endpointID,
		"payload": "endpoint",
	}); err != nil {
		t.Fatalf("insert unowned endpoint: %v", err)
	}
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{
		"_id":         bson.NewObjectID(),
		"event_id":    eventID,
		"endpoint_id": endpointID,
		"payload":     "delivery",
	}); err != nil {
		t.Fatalf("insert unowned delivery: %v", err)
	}
	if _, err := db.Collection("delivery_attempts").InsertOne(ctx, bson.M{
		"_id":         bson.NewObjectID(),
		"event_id":    eventID,
		"endpoint_id": endpointID,
		"payload":     "attempt",
	}); err != nil {
		t.Fatalf("insert unowned delivery attempt: %v", err)
	}

	plan, err := InspectLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("inspect partially migrated database: %v", err)
	}
	if !plan.SafeToApply || plan.Complete {
		t.Fatalf("expected safe, incomplete migration plan; got: %+v", plan)
	}
	if plan.Collections[0].Owned != 1 || plan.Collections[0].Unowned != 0 {
		t.Fatalf("events should already be migrated: %+v", plan.Collections[0])
	}

	resumed, err := ApplyLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("resume tenant backfill: %v", err)
	}
	if !resumed.Complete {
		t.Fatalf("expected resumed migration to complete; got: %+v", resumed)
	}

	for _, collectionName := range legacyTenantCollections {
		var doc bson.M
		if err := db.Collection(collectionName).FindOne(ctx, bson.M{}).Decode(&doc); err != nil {
			t.Fatalf("read migrated document from %s: %v", collectionName, err)
		}
		if got := doc["tenant_id"]; got != "tenant-acme" {
			t.Errorf("%s tenant_id = %v, want tenant-acme", collectionName, got)
		}
	}
}

func TestApplyLegacyTenantBackfillBlocksMixedTenantOwnership(t *testing.T) {
	db := newTenantBackfillTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id":       "other-tenant-event",
		"tenant_id": "tenant-other",
	}); err != nil {
		t.Fatalf("insert other-tenant event: %v", err)
	}
	if _, err := db.Collection("deliveries").InsertOne(ctx, bson.M{"_id": "unowned-delivery"}); err != nil {
		t.Fatalf("insert unowned delivery: %v", err)
	}

	report, err := InspectLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("inspect mixed ownership: %v", err)
	}
	if report.SafeToApply {
		t.Fatalf("expected mixed ownership to block apply: %+v", report)
	}
	if _, err := ApplyLegacyTenantBackfill(ctx, db, "tenant-acme"); err == nil {
		t.Fatal("expected apply to reject mixed tenant ownership")
	}

	count, err := db.Collection("deliveries").CountDocuments(ctx, bson.M{"_id": "unowned-delivery", "tenant_id": bson.M{"$exists": false}})
	if err != nil {
		t.Fatalf("count unchanged delivery: %v", err)
	}
	if count != 1 {
		t.Fatalf("blocked apply modified unowned delivery; count = %d", count)
	}
}

func TestApplyLegacyTenantBackfillBlocksMalformedTenantID(t *testing.T) {
	db := newTenantBackfillTestDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if _, err := db.Collection("events").InsertOne(ctx, bson.M{
		"_id":       "malformed-event",
		"tenant_id": 42,
	}); err != nil {
		t.Fatalf("insert malformed event: %v", err)
	}
	if _, err := db.Collection("endpoints").InsertOne(ctx, bson.M{"_id": "unowned-endpoint"}); err != nil {
		t.Fatalf("insert unowned endpoint: %v", err)
	}

	report, err := InspectLegacyTenantBackfill(ctx, db, "tenant-acme")
	if err != nil {
		t.Fatalf("inspect malformed ownership: %v", err)
	}
	if report.SafeToApply {
		t.Fatalf("expected malformed tenant_id to block apply: %+v", report)
	}
	if _, err := ApplyLegacyTenantBackfill(ctx, db, "tenant-acme"); err == nil {
		t.Fatal("expected apply to reject malformed tenant_id")
	}
}
