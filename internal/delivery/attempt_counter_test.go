package delivery

import (
	"context"
	"testing"
	"time"

	"go.mongodb.org/mongo-driver/v2/bson"
)

// TestRecordFailureSurvivesCanceledContext reproduces issue #239:
// an attempt interrupted by context cancellation must still record its
// failure against the delivery, so the next claim derives AttemptNumber 2
// instead of re-deriving 1.
func TestRecordFailureSurvivesCanceledContext(t *testing.T) {
	db := newWorkerIntegrationDB(t)

	eventID := insertWorkerIntegrationEvent(t, db.events)
	// The URL is never dialed in this test; it only has to pass
	// validateEndpointURL on claim, which requires AllowPrivateWebhookURLs
	// for a loopback address.
	endpointID := insertWorkerIntegrationEndpoint(
		t, db.endpoints, "http://127.0.0.1:1/hook", "", 3,
	)
	deliveryID := insertWorkerIntegrationDelivery(
		t, db.deliveries, eventID, endpointID, 3,
	)

	worker := NewWorker(
		db.events, db.endpoints, db.deliveries, db.attempts,
		nil,
		Config{
			PollInterval:            time.Second,
			RequestTimeout:          5 * time.Second,
			LeaseDuration:           30 * time.Second,
			Concurrency:             1,
			AllowPrivateWebhookURLs: true,
		},
	)

	ctx := context.Background()

	// --- child 1: claims, then is interrupted before the failure is written ---
	claimed1, err := worker.claim(ctx)
	if err != nil {
		t.Fatalf("child1 claim: %v", err)
	}
	if claimed1.Delivery.ID != deliveryID {
		t.Fatalf("child1 claimed %s, want %s", claimed1.Delivery.ID.Hex(), deliveryID.Hex())
	}

	// Simulate SIGTERM: the worker context is cancelled before
	// recordFailure runs.
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()

	if err := worker.recordFailure(
		canceledCtx, claimed1.Delivery, "interrupted", nil,
	); err != nil {
		t.Fatalf("recordFailure on canceled ctx: %v", err)
	}

	// --- child 2: reclaims ---
	// recordFailure scheduled a retry delay (~2s at attempt 1); rewind
	// next_attempt_at so the claim filter picks the delivery up now.
	if _, err := db.deliveries.UpdateOne(
		ctx,
		bson.M{"_id": deliveryID},
		bson.M{"$set": bson.M{
			"next_attempt_at": time.Now().UTC().Add(-time.Second),
		}},
	); err != nil {
		t.Fatalf("rewind next_attempt_at: %v", err)
	}

	claimed2, err := worker.claim(ctx)
	if err != nil {
		t.Fatalf("child2 claim: %v", err)
	}
	if claimed2.Delivery.ID != deliveryID {
		t.Fatalf("child2 claimed %s, want %s", claimed2.Delivery.ID.Hex(), deliveryID.Hex())
	}

	// The failure from child1 must have been recorded against the
	// delivery. Before the fix, this stayed 0 because recordFailure used
	// the cancelled worker context, and child2 re-derived AttemptNumber 1.
	if claimed2.Delivery.Attempts != 1 {
		t.Fatalf(
			"child2 delivery.Attempts = %d, want 1 "+
				"(interrupted attempt's failure was not recorded)",
			claimed2.Delivery.Attempts,
		)
	}

	if err := worker.recordSuccess(ctx, claimed2.Delivery); err != nil {
		t.Fatalf("recordSuccess: %v", err)
	}

	// The next claim would derive AttemptNumber = delivery.Attempts + 1 = 2.
	// Confirm the persisted state reflects the two completed attempts.
	final := readWorkerDeliveryState(t, db.deliveries, deliveryID)
	if final.Status != StatusDelivered {
		t.Fatalf("final status = %s, want %s", final.Status, StatusDelivered)
	}
	if final.Attempts != 1 {
		t.Fatalf("final delivery.Attempts = %d, want 1", final.Attempts)
	}
}
