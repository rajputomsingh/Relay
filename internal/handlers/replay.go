package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/rajputomsingh/relay/internal/tracing"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
)

// replay godoc
// @Summary      Replay a failed event
// @Description  Requeues the failed child deliveries for a failed event. Successful deliveries are untouched. Preserves attempt history across replay cycles.
// @Tags         events
// @Produce      json
// @Security     ApiKeyAuth
// @Param        id  path  string  true  "Event ID (MongoDB ObjectID hex)"
// @Success      202  {object}  map[string]interface{}
// @Failure      400  {object}  map[string]string
// @Failure      401  {object}  map[string]string
// @Failure      409  {object}  map[string]string
// @Failure      500  {object}  map[string]string
// @Failure      503  {object}  map[string]string
// @Router       /v1/events/{id}/replay [post]
func (h *EventsHandler) replay(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeEventJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": "method not allowed",
		})
		return
	}

	tid, ok := tenant.FromContext(r.Context())
	if !ok {
		writeEventJSON(w, http.StatusUnauthorized, map[string]any{
			"error": "tenant context missing",
		})
		return
	}

	const suffix = "/replay"
	path := strings.TrimPrefix(r.URL.Path, "/v1/events/")
	if !strings.HasSuffix(path, suffix) {
		http.NotFound(w, r)
		return
	}

	id := strings.TrimSuffix(path, suffix)
	if id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}

	objectID, err := bson.ObjectIDFromHex(id)
	if err != nil {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid event ID",
		})
		return
	}

	if h.deliveries == nil || h.aggregator == nil {
		writeEventJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "webhook delivery is disabled",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	now := time.Now().UTC()

	// Step 1: atomically claim the replay operation.
	// The tenant filter prevents another tenant from claiming this event.
	var parent bson.M
	err = h.collection.FindOneAndUpdate(
		ctx,
		bson.M{
			"_id":             objectID,
			"tenant_id":       string(tid),
			"delivery_status": lifecycle.StatusFailed,
			"$or": bson.A{
				bson.M{"replay_in_flight": bson.M{"$exists": false}},
				bson.M{"replay_in_flight": false},
				bson.M{"replay_claimed_at": bson.M{
					"$lte": now.Add(-30 * time.Second),
				}},
			},
		},
		bson.M{
			"$set": bson.M{
				"last_replayed_at":  now,
				"replay_in_flight":  true,
				"replay_claimed_at": now,
			},
			"$inc": bson.M{"replay_count": 1},
		},
		options.FindOneAndUpdate().SetReturnDocument(options.After),
	).Decode(&parent)

	if err != nil {
		if errors.Is(err, mongo.ErrNoDocuments) {
			writeEventJSON(w, http.StatusConflict, map[string]any{
				"error": "event not found, delivery status is not failed, or replay already in progress",
			})
			return
		}

		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "failed to claim replay",
		})
		return
	}

	// Release only the claim belonging to this tenant and this
	// particular replay operation.
	releaseClaim := func() {
		releaseCtx, releaseCancel := context.WithTimeout(
			context.Background(),
			3*time.Second,
		)
		defer releaseCancel()

		_, _ = h.collection.UpdateOne(
			releaseCtx,
			bson.M{
				"_id":               objectID,
				"tenant_id":         string(tid),
				"replay_in_flight":  true,
				"replay_claimed_at": now,
			},
			bson.M{
				"$unset": bson.M{
					"replay_in_flight":  "",
					"replay_claimed_at": "",
				},
			},
		)
	}

	original, _ := parent["traceparent"].(string)
	tracing.Link(ctx, original)

	currentCycle := 0
	switch v := parent["replay_count"].(type) {
	case int32:
		currentCycle = int(v)
	case int64:
		currentCycle = int(v)
	case int:
		currentCycle = v
	}

	// Step 2: requeue failed deliveries belonging to this tenant only.
	set := bson.M{
		"status":       "pending",
		"attempts":     0,
		"replay_cycle": currentCycle,
		"updated_at":   now,
	}
	unset := bson.M{
		"failed_at":       "",
		"delivered_at":    "",
		"last_error":      "",
		"lease_until":     "",
		"lease_token":     "",
		"next_attempt_at": "",
	}
	if replayParent := tracing.Traceparent(ctx); replayParent != "" {
		set["traceparent"] = replayParent
	} else {
		// A later worker must not join a previous replay's trace.
		unset["traceparent"] = ""
	}
	result, err := h.deliveries.UpdateMany(
		ctx,
		bson.M{
			"event_id":  objectID,
			"tenant_id": string(tid),
			"status":    "failed",
		},
		bson.M{"$set": set, "$unset": unset},
	)
	if err != nil {
		releaseClaim()
		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "failed to requeue deliveries",
		})
		return
	}

	if result.MatchedCount == 0 {
		releaseClaim()
		writeEventJSON(w, http.StatusConflict, map[string]any{
			"error": "event has no failed deliveries to replay",
		})
		return
	}

	// Step 3: recompute parent state from child deliveries.
	// The reconciler repairs state if aggregation fails.
	_ = h.aggregator.AggregateEvent(ctx, tid, objectID)

	releaseClaim()

	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)

	_ = json.NewEncoder(w).Encode(map[string]any{
		"status":              "replay_queued",
		"event_id":            objectID.Hex(),
		"idempotency_key":     parent["idempotency_key"],
		"deliveries_requeued": result.ModifiedCount,
	})
}
