package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"reflect"
	"strings"
	"time"

	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/rajputomsingh/relay/internal/tracing"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const maxEventBody = 1 << 20

// FanoutService creates per-endpoint deliveries for accepted events.
type FanoutService interface {
	CreateDeliveries(
		ctx context.Context,
		tid tenant.TenantID,
		eventID bson.ObjectID,
		source string,
		eventType string,
	) error
}

// EventsHandler handles event ingestion and replay operations.
// Authentication and tenant resolution are handled by auth.Middleware.
type EventsHandler struct {
	collection *mongo.Collection
	deliveries *mongo.Collection
	fanout     FanoutService
	aggregator *lifecycle.Aggregator
}

type createEventRequest struct {
	Source    string         `json:"source"`
	EventType string         `json:"event_type"`
	Data      map[string]any `json:"data"`
}

func NewEventsHandler(
	collection *mongo.Collection,
	deliveries *mongo.Collection,
	fanout FanoutService,
	aggregator *lifecycle.Aggregator,
) *EventsHandler {
	return &EventsHandler{
		collection: collection,
		deliveries: deliveries,
		fanout:     fanout,
		aggregator: aggregator,
	}
}

func (h *EventsHandler) Register(mux *http.ServeMux) {
	mux.HandleFunc("/v1/events", tracing.Handler("/v1/events", h.create))
	mux.HandleFunc("/v1/events/", tracing.Handler("/v1/events/{id}/replay", h.replay))
}

// create godoc
// @Summary      Submit an event
// @Description  Ingests an event and enqueues it for delivery. Retrying the same payload with the same tenant and key returns the original event ID. A different payload with that key returns 409.
// @Tags         events
// @Accept       json
// @Produce      json
// @Security     ApiKeyAuth
// @Param        Idempotency-Key header string true "Client-generated idempotency key"
// @Param        event body createEventRequest true "Event payload"
// @Success      202  {object}  map[string]interface{}
// @Success      200  {object}  map[string]interface{}
// @Failure      401  {object}  map[string]string
// @Failure      400  {object}  map[string]string
// @Failure      413  {object}  map[string]string
// @Failure      409  {object}  map[string]string
// @Failure      500  {object}  map[string]string
// @Router       /v1/events [post]
func (h *EventsHandler) create(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		writeEventJSON(w, http.StatusMethodNotAllowed, map[string]any{
			"error": "method not allowed",
		})
		return
	}

	key := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if len(key) == 0 || len(key) > 128 {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "Idempotency-Key must contain 1 to 128 characters",
		})
		return
	}

	if r.ContentLength > maxEventBody {
		writeEventJSON(w, http.StatusRequestEntityTooLarge, map[string]any{
			"error": "request body exceeds 1 MiB",
		})
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxEventBody)
	defer func() {
		// Closing the request body is best-effort; it must not replace the handler's result.
		_ = r.Body.Close()
	}()

	decoder := json.NewDecoder(r.Body)
	decoder.DisallowUnknownFields()

	var req createEventRequest
	if err := decoder.Decode(&req); err != nil {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid JSON event payload",
		})
		return
	}

	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "request must contain exactly one JSON object",
		})
		return
	}

	req.Source = strings.TrimSpace(req.Source)
	req.EventType = strings.TrimSpace(req.EventType)

	if req.Source == "" || len(req.Source) > 200 {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "source is required and must be at most 200 characters",
		})
		return
	}

	if req.EventType == "" || len(req.EventType) > 200 {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "event_type is required and must be at most 200 characters",
		})
		return
	}

	if req.Data == nil {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "data must be a JSON object",
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()

	tid, ok := tenant.FromContext(r.Context())
	if !ok {
		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "tenant context missing",
		})
		return
	}

	deliveryStatus := "disabled"
	if h.fanout != nil {
		deliveryStatus = "managed"
	}

	now := time.Now().UTC()

	doc := bson.M{
		"tenant_id":         string(tid),
		"source":            req.Source,
		"event_type":        req.EventType,
		"data":              req.Data,
		"idempotency_key":   key,
		"received_at":       now,
		"status":            "accepted",
		"delivery_status":   deliveryStatus,
		"delivery_attempts": 0,
	}

	if parent := tracing.Traceparent(ctx); parent != "" {
		doc["traceparent"] = parent
	}

	persistCtx, span := tracing.Start(ctx, "event.persist")
	result, err := h.collection.InsertOne(persistCtx, doc)
	tracing.End(span, err != nil && !mongo.IsDuplicateKeyError(err))
	if err != nil {
		if mongo.IsDuplicateKeyError(err) {
			id, same, lookupErr := h.matchExistingEvent(ctx, tid, key, req)
			if lookupErr != nil {
				writeEventJSON(w, http.StatusInternalServerError, map[string]any{"error": "failed to retrieve existing event"})
				return
			}
			if !same {
				writeEventJSON(w, http.StatusConflict, map[string]any{"error": "idempotency key was used with a different event payload"})
				return
			}
			writeEventJSON(w, http.StatusOK, map[string]any{
				"status":          "already_accepted",
				"event_id":        id.Hex(),
				"idempotency_key": key,
			})
			return
		}

		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "failed to persist event",
		})
		return
	}

	eventID, ok := result.InsertedID.(bson.ObjectID)
	if !ok {
		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "failed to persist event",
		})
		return
	}

	if h.fanout != nil {
		if err := h.fanout.CreateDeliveries(
			ctx,
			tid,
			eventID,
			req.Source,
			req.EventType,
		); err != nil {
			writeEventJSON(w, http.StatusInternalServerError, map[string]any{
				"error":    "event accepted but fan-out failed",
				"event_id": eventID.Hex(),
			})
			return
		}
	}

	writeEventJSON(w, http.StatusAccepted, map[string]any{
		"status":          "accepted",
		"event_id":        result.InsertedID,
		"idempotency_key": key,
	})
}

func (h *EventsHandler) matchExistingEvent(ctx context.Context, tid tenant.TenantID, key string, req createEventRequest) (bson.ObjectID, bool, error) {
	raw, err := h.collection.FindOne(ctx, bson.M{"tenant_id": string(tid), "idempotency_key": key}).Raw()
	if err != nil {
		return bson.NilObjectID, false, err
	}
	var existing struct {
		ID        bson.ObjectID  `bson:"_id"`
		Source    string         `bson:"source"`
		EventType string         `bson:"event_type"`
		Data      map[string]any `bson:"data"`
	}
	decoder := bson.NewDecoder(bson.NewDocumentReader(bytes.NewReader(raw)))
	decoder.DefaultDocumentM()
	if err := decoder.Decode(&existing); err != nil {
		return bson.NilObjectID, false, err
	}
	// Convert BSON documents and arrays back to JSON values before comparing.
	data, err := json.Marshal(existing.Data)
	if err != nil {
		return bson.NilObjectID, false, err
	}
	var normalized map[string]any
	if err := json.Unmarshal(data, &normalized); err != nil {
		return bson.NilObjectID, false, err
	}
	return existing.ID, existing.Source == req.Source && existing.EventType == req.EventType && reflect.DeepEqual(normalized, req.Data), nil
}

func writeEventJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}
