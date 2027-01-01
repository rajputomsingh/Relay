package delivery

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/rajputomsingh/relay/internal/endpoints"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/security"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/rajputomsingh/relay/internal/tracing"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

const (
	minRateLimitDeferral     = 100 * time.Millisecond
	maxRateLimitClaimRetries = 4
)

var errRateLimited = errors.New("delivery deferred by endpoint rate limit")

// Config controls the multi-endpoint delivery worker.
type Config struct {
	PollInterval   time.Duration
	RequestTimeout time.Duration
	LeaseDuration  time.Duration
	Concurrency    int
	Logger         *slog.Logger

	// AllowPrivateWebhookURLs permits delivery to private, loopback, and
	// link-local destinations (such as localhost in development or tests).
	// When false (the default), SSRF protections validate destinations on
	// claim and block non-public IPs at socket dial time.
	AllowPrivateWebhookURLs bool

	// ClusterRateLimit enables MongoDB-backed per-endpoint rate limiting
	// shared across Relay instances. Requires RateLimitsCollection.
	// When false (the default), rate limiting is process-local.
	ClusterRateLimit bool

	// RateLimitsCollection is the MongoDB collection used for cluster-wide
	// rate limiting. Required when ClusterRateLimit is true; ignored otherwise.
	RateLimitsCollection *mongo.Collection
}

// Worker processes deliveries for every enabled endpoint.
type Worker struct {
	events                *mongo.Collection
	endpoints             *mongo.Collection
	deliveries            *mongo.Collection
	attempts              *mongo.Collection
	aggregator            *lifecycle.Aggregator
	config                Config
	logger                *slog.Logger
	client                *http.Client
	resolver              security.Resolver
	rateLimiter           rateLimiter
	healthMu              sync.RWMutex
	lastProcessedAt       time.Time
	lastPolledAt          time.Time
	processingErrorsTotal int64
	inFlight              atomic.Int64
}

type claimResult struct {
	parent   trace.SpanContext
	Delivery Delivery
	Event    eventRecord
	Endpoint endpoints.Endpoint
}

type eventRecord struct {
	ID             bson.ObjectID  `bson:"_id"`
	TenantID       string         `bson:"tenant_id"`
	Source         string         `bson:"source"`
	EventType      string         `bson:"event_type"`
	Data           map[string]any `bson:"data"`
	IdempotencyKey string         `bson:"idempotency_key"`
	ReceivedAt     time.Time      `bson:"received_at"`
}

type webhookPayload struct {
	EventID        string         `json:"event_id"`
	Source         string         `json:"source"`
	EventType      string         `json:"event_type"`
	Data           map[string]any `json:"data"`
	IdempotencyKey string         `json:"idempotency_key"`
	ReceivedAt     time.Time      `json:"received_at"`
}

// NewWorker constructs the multi-endpoint delivery worker.
func NewWorker(
	events *mongo.Collection,
	endpointsCollection *mongo.Collection,
	deliveries *mongo.Collection,
	attempts *mongo.Collection,
	aggregator *lifecycle.Aggregator,
	cfg Config,
) *Worker {
	return newWorkerWithResolver(
		events,
		endpointsCollection,
		deliveries,
		attempts,
		aggregator,
		cfg,
		nil,
	)
}

func newWorkerWithResolver(
	events *mongo.Collection,
	endpointsCollection *mongo.Collection,
	deliveries *mongo.Collection,
	attempts *mongo.Collection,
	aggregator *lifecycle.Aggregator,
	cfg Config,
	resolver security.Resolver,
) *Worker {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if resolver == nil {
		resolver = net.DefaultResolver
	}

	worker := &Worker{
		events:     events,
		endpoints:  endpointsCollection,
		deliveries: deliveries,
		attempts:   attempts,
		aggregator: aggregator,
		config:     cfg,
		logger:     logger,
		resolver:   resolver,
		client: &http.Client{
			Timeout: cfg.RequestTimeout,
			Transport: security.NewTransport(security.DestinationOptions{
				AllowPrivate: cfg.AllowPrivateWebhookURLs,
				Resolver:     resolver,
			}),
			CheckRedirect: func(req *http.Request, via []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
	}

	switch {
	case cfg.ClusterRateLimit && cfg.RateLimitsCollection != nil:
		worker.rateLimiter = newMongoRateLimiter(cfg.RateLimitsCollection, logger)
	case cfg.ClusterRateLimit:
		logger.Error("cluster rate limiting enabled without rate_limits collection; falling back to local limiter")
		worker.rateLimiter = newLocalRateLimiter()
	default:
		worker.rateLimiter = newLocalRateLimiter()
	}

	return worker
}

func (w *Worker) validateConfig() error {
	switch {
	case w.config.PollInterval <= 0:
		return errors.New("poll interval must be positive")
	case w.config.RequestTimeout <= 0:
		return errors.New("request timeout must be positive")
	case w.config.LeaseDuration <= w.config.RequestTimeout:
		return errors.New("lease duration must be greater than request timeout")
	case w.config.Concurrency < 1 || w.config.Concurrency > 32:
		return errors.New("concurrency must be between 1 and 32")
	case w.config.ClusterRateLimit && w.config.RateLimitsCollection == nil:
		return errors.New("cluster rate limiting requires a rate_limits collection")
	}
	return nil
}

func (w *Worker) Run(ctx context.Context) {
	if err := w.validateConfig(); err != nil {
		w.logger.Error("delivery worker configuration invalid", "reason", err.Error())
		return
	}

	w.logger.Info("delivery worker started", "concurrency", w.config.Concurrency)

	var wg sync.WaitGroup
	for i := 0; i < w.config.Concurrency; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			w.workerLoop(ctx)
		}()
	}

	wg.Wait()
	w.logger.Info("delivery worker stopped")
}

func (w *Worker) workerLoop(ctx context.Context) {
	ticker := time.NewTicker(w.config.PollInterval)
	defer ticker.Stop()

	for {
		if ctx.Err() != nil {
			return
		}

		err := w.processOne(ctx)
		if w.recordPollOutcome(err, ctx.Err(), time.Now().UTC()) {
			w.logger.Error("delivery worker processing failed", "error_type", fmt.Sprintf("%T", err))
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

func (w *Worker) recordPollOutcome(err error, ctxErr error, now time.Time) bool {
	w.healthMu.Lock()
	defer w.healthMu.Unlock()

	switch {
	case err == nil:
		w.lastPolledAt = now
		w.lastProcessedAt = now
		return false
	case errors.Is(err, mongo.ErrNoDocuments):
		w.lastPolledAt = now
		return false
	case errors.Is(err, errRateLimited):
		// Deferrals due to rate limiting are neither processed deliveries
		// nor an idle queue; leaving lastPolledAt unchanged exposes
		// prolonged rate-limit starvation via /v1/health.
		return false
	default:
		if ctxErr == nil {
			w.processingErrorsTotal++
			return true
		}
		return false
	}
}

func rateLimitDeferralDelay(retryAfter time.Duration) time.Duration {
	if retryAfter < minRateLimitDeferral {
		return minRateLimitDeferral
	}
	return retryAfter
}

func (w *Worker) LastProcessedAt() time.Time {
	w.healthMu.RLock()
	defer w.healthMu.RUnlock()
	return w.lastProcessedAt
}

func (w *Worker) LastPolledAt() time.Time {
	w.healthMu.RLock()
	defer w.healthMu.RUnlock()
	return w.lastPolledAt
}

func (w *Worker) ProcessingErrorsTotal() int64 {
	w.healthMu.RLock()
	defer w.healthMu.RUnlock()
	return w.processingErrorsTotal
}

func (w *Worker) InFlightDeliveries() int {
	return int(w.inFlight.Load())
}

// aggregate is a best-effort wrapper around the lifecycle aggregator.
func (w *Worker) aggregate(ctx context.Context, tid tenant.TenantID, eventID bson.ObjectID) {
	if w.aggregator == nil {
		return
	}
	aggregateCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := w.aggregator.AggregateEvent(aggregateCtx, tid, eventID); err != nil {
		w.logger.Error(
			"lifecycle aggregation failed",
			"event_id", eventID.Hex(),
			"error_type", fmt.Sprintf("%T", err),
		)
	}
}

func (w *Worker) claim(ctx context.Context) (_ claimResult, err error) {
	if err := w.failExhaustedLeases(ctx); err != nil {
		return claimResult{}, err
	}

	now := time.Now().UTC()
	leaseToken := bson.NewObjectID().Hex()

	filter := bson.M{
		// The worker is a global dispatcher, but it must never claim legacy
		// or malformed records that cannot be assigned to a tenant.
		"tenant_id": bson.M{"$type": "string", "$regex": "\\S"},
		"$or": []bson.M{
			{
				"status": StatusPending,
				"$or": []bson.M{
					{"next_attempt_at": bson.M{"$exists": false}},
					{"next_attempt_at": bson.M{"$lte": now}},
				},
			},
			{
				"status":      StatusProcessing,
				"lease_until": bson.M{"$lte": now},
			},
		},
	}
	if throttled := w.rateLimiter.throttledEndpoints(ctx); len(throttled) > 0 {
		filter["endpoint_id"] = bson.M{"$nin": throttled}
	}

	update := bson.M{
		"$set": bson.M{
			"status":      StatusProcessing,
			"lease_until": now.Add(w.config.LeaseDuration),
			"lease_token": leaseToken,
			"updated_at":  now,
		},
	}

	// Ignore a missing or malformed trace field without losing the lease.
	var row struct {
		Delivery    `bson:",inline"`
		Traceparent bson.RawValue `bson:"traceparent"`
	}
	err = w.deliveries.FindOneAndUpdate(
		ctx,
		filter,
		update,
		options.FindOneAndUpdate().
			SetSort(bson.D{
				{Key: "next_attempt_at", Value: 1},
				{Key: "created_at", Value: 1},
			}).
			SetReturnDocument(options.After),
	).Decode(&row)
	if err != nil {
		return claimResult{}, err
	}
	delivery := row.Delivery

	// The parent is only known once the atomic claim returns. Include
	// claim latency without producing a span for each empty poll.
	parent, _ := row.Traceparent.StringValueOK()
	ctx, span := tracing.Start(tracing.Resume(ctx, parent), "delivery.claim", trace.WithTimestamp(now))
	defer func() { tracing.End(span, err != nil) }()

	var event eventRecord
	if err := delivery.ValidateTenant(); err != nil {
		return claimResult{}, fmt.Errorf("worker: refusing claimed delivery: %w", err)
	}

	err = w.events.FindOne(
		ctx,
		bson.M{"_id": delivery.EventID, "tenant_id": delivery.TenantID},
	).Decode(&event)
	if errors.Is(err, mongo.ErrNoDocuments) {
		if terr := w.recordTerminalFailure(ctx, delivery, "event not found"); terr != nil {
			w.logger.Error("failed to mark delivery as failed for missing event", "delivery_id", delivery.ID.Hex(), "error_type", fmt.Sprintf("%T", terr))
		}
		return claimResult{}, mongo.ErrNoDocuments
	}
	if err != nil {
		return claimResult{}, fmt.Errorf("load event: %w", err)
	}

	var ep endpoints.Endpoint
	err = w.endpoints.FindOne(
		ctx,
		bson.M{"_id": delivery.EndpointID, "tenant_id": delivery.TenantID},
	).Decode(&ep)
	if errors.Is(err, mongo.ErrNoDocuments) {
		if terr := w.recordTerminalFailure(ctx, delivery, "endpoint not found"); terr != nil {
			w.logger.Error("failed to mark delivery as failed for missing endpoint", "delivery_id", delivery.ID.Hex(), "error_type", fmt.Sprintf("%T", terr))
		}
		return claimResult{}, mongo.ErrNoDocuments
	}
	if err != nil {
		return claimResult{}, fmt.Errorf("load endpoint: %w", err)
	}

	if event.TenantID != delivery.TenantID {
		return claimResult{}, errors.New("worker: event tenant mismatch")
	}
	if ep.TenantID != delivery.TenantID {
		return claimResult{}, errors.New("worker: endpoint tenant mismatch")
	}

	if !ep.Enabled {
		if terr := w.recordTerminalFailure(ctx, delivery, "endpoint disabled"); terr != nil {
			w.logger.Error("failed to mark delivery as failed for disabled endpoint", "delivery_id", delivery.ID.Hex(), "error_type", fmt.Sprintf("%T", terr))
		}
		return claimResult{}, mongo.ErrNoDocuments
	}

	if err := w.validateEndpointURL(ctx, ep.URL); err != nil {
		w.logger.Warn("delivery blocked by SSRF policy on claim",
			"delivery_id", delivery.ID.Hex(),
			"endpoint_id", ep.ID.Hex(),
			"error_type", fmt.Sprintf("%T", err))
		if terr := w.recordTerminalFailure(ctx, delivery, "endpoint URL blocked by SSRF policy"); terr != nil {
			w.logger.Error("failed to mark delivery as failed for blocked endpoint URL", "delivery_id", delivery.ID.Hex(), "error_type", fmt.Sprintf("%T", terr))
		}
		return claimResult{}, mongo.ErrNoDocuments
	}

	return claimResult{Delivery: delivery, Event: event, Endpoint: ep, parent: span.SpanContext()}, nil
}

func (w *Worker) validateEndpointURL(ctx context.Context, rawURL string) error {
	trimmed := strings.TrimSpace(rawURL)
	u, err := url.ParseRequestURI(trimmed)
	if err != nil || u.Hostname() == "" || (u.Scheme != "https" && u.Scheme != "http") || u.User != nil {
		return fmt.Errorf("%w: invalid endpoint URL", security.ErrBlockedDestination)
	}
	return security.ValidateDestinationURL(ctx, u, security.DestinationOptions{
		AllowPrivate: w.config.AllowPrivateWebhookURLs,
		Resolver:     w.resolver,
	})
}

func (w *Worker) failExhaustedLeases(ctx context.Context) error {
	now := time.Now().UTC()

	cursor, err := w.deliveries.Find(
		ctx,
		bson.M{
			"tenant_id":   bson.M{"$type": "string", "$regex": "\\S"},
			"status":      StatusProcessing,
			"lease_until": bson.M{"$lte": now},
			"$expr":       bson.M{"$gte": bson.A{"$attempts", "$max_attempts"}},
		},
		options.Find().SetProjection(bson.M{"_id": 1, "event_id": 1, "tenant_id": 1}),
	)
	if err != nil {
		return fmt.Errorf("list exhausted deliveries: %w", err)
	}

	type affectedEvent struct {
		TenantID string
		EventID  bson.ObjectID
	}
	affectedEvents := make(map[affectedEvent]struct{})
	for cursor.Next(ctx) {
		var row struct {
			EventID  bson.ObjectID `bson:"event_id"`
			TenantID string        `bson:"tenant_id"`
		}
		if err := cursor.Decode(&row); err != nil {
			_ = cursor.Close(ctx)
			return fmt.Errorf("decode exhausted delivery: %w", err)
		}
		if row.TenantID == "" {
			_ = cursor.Close(ctx)
			return errors.New("worker: exhausted delivery has no tenant ID")
		}
		affectedEvents[affectedEvent{TenantID: row.TenantID, EventID: row.EventID}] = struct{}{}
	}
	if err := cursor.Err(); err != nil {
		_ = cursor.Close(ctx)
		return fmt.Errorf("iterate exhausted deliveries: %w", err)
	}
	_ = cursor.Close(ctx)

	if len(affectedEvents) == 0 {
		return nil
	}

	result, err := w.deliveries.UpdateMany(
		ctx,
		bson.M{
			"tenant_id":   bson.M{"$type": "string", "$regex": "\\S"},
			"status":      StatusProcessing,
			"lease_until": bson.M{"$lte": now},
			"$expr":       bson.M{"$gte": bson.A{"$attempts", "$max_attempts"}},
		},
		bson.M{
			"$set": bson.M{
				"status":     StatusFailed,
				"failed_at":  now,
				"updated_at": now,
				"last_error": "Delivery lease expired after maximum attempts",
			},
			"$unset": bson.M{
				"lease_until":     "",
				"lease_token":     "",
				"next_attempt_at": "",
			},
		},
	)
	if err != nil {
		return fmt.Errorf("recover exhausted delivery leases: %w", err)
	}

	if result.ModifiedCount > 0 {
		w.logger.Warn("expired delivery leases exhausted", "count", result.ModifiedCount)
		for evt := range affectedEvents {
			w.aggregate(ctx, tenant.TenantID(evt.TenantID), evt.EventID)
		}
	}

	return nil
}

func (w *Worker) processOne(ctx context.Context) (err error) {
	var (
		claim       claimResult
		rateLimited bool
	)

	for attempt := 0; attempt <= maxRateLimitClaimRetries; attempt++ {
		c, err := w.claim(ctx)
		if err != nil {
			if errors.Is(err, mongo.ErrNoDocuments) && rateLimited {
				return errRateLimited
			}
			return err
		}

		allowed, retryAfter := w.rateLimiter.allow(ctx, c.Endpoint.ID, c.Endpoint.RateLimitRPS)
		if allowed {
			claim = c
			rateLimited = false
			break
		}

		rateLimited = true
		delay := rateLimitDeferralDelay(retryAfter)
		w.logger.Info("delivery deferred by endpoint rate limit",
			"delivery_id", c.Delivery.ID.Hex(),
			"endpoint_id", c.Endpoint.ID.Hex(),
			"rate_limit_rps", c.Endpoint.RateLimitRPS,
			"defer_ms", delay.Milliseconds())
		if err := w.releaseClaim(ctx, c.Delivery, delay); err != nil {
			w.logger.Error("failed to release rate-limited claim",
				"delivery_id", c.Delivery.ID.Hex(),
				"error_type", fmt.Sprintf("%T", err))
			return err
		}
	}

	if rateLimited {
		return errRateLimited
	}

	delivery := claim.Delivery
	event := claim.Event
	endpoint := claim.Endpoint

	if claim.parent.IsValid() {
		ctx = trace.ContextWithSpanContext(ctx, claim.parent)
	}
	ctx, span := tracing.Start(ctx, "delivery.attempt", trace.WithSpanKind(trace.SpanKindConsumer))

	w.inFlight.Add(1)
	defer w.inFlight.Add(-1)

	startedAt := time.Now().UTC()
	httpStatus := 0
	var attemptErr error
	outcome := "failed"

	defer func() {
		finishedAt := time.Now().UTC()
		durationMS := finishedAt.Sub(startedAt).Milliseconds()

		attempt := Attempt{
			TenantID:      delivery.TenantID,
			EventID:       event.ID,
			EndpointID:    endpoint.ID,
			AttemptNumber: delivery.Attempts + 1,
			ReplayCycle:   delivery.ReplayCycle,
			StartedAt:     startedAt,
			FinishedAt:    finishedAt,
			DurationMS:    durationMS,
			HTTPStatus:    httpStatus,
			Outcome:       outcome,
		}
		if attemptErr != nil {
			attempt.Error = attemptErr.Error()
		}

		var saveErr error
		if err := delivery.ValidateTenant(); err != nil {
			saveErr = fmt.Errorf("worker: refusing to write attempt: %w", err)
			w.logger.Error("refusing to write attempt without valid tenant",
				"delivery_id", delivery.ID.Hex())
		} else {
			saveCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_, saveErr = w.attempts.InsertOne(saveCtx, attempt)
			cancel()
		}

		if saveErr != nil {
			w.logger.Error("delivery attempt history write failed",
				"delivery_id", delivery.ID.Hex(),
				"event_id", event.ID.Hex(),
				"endpoint_id", endpoint.ID.Hex(),
				"error_type", fmt.Sprintf("%T", saveErr))
		}
		if span.IsRecording() {
			span.SetAttributes(attribute.Int("delivery.attempt", attempt.AttemptNumber),
				attribute.Int("delivery.replay_cycle", attempt.ReplayCycle), attribute.String("delivery.outcome", outcome))
		}
		tracing.End(span, err != nil || attemptErr != nil || saveErr != nil)

		attrs := []any{
			"delivery_id", delivery.ID.Hex(),
			"event_id", event.ID.Hex(),
			"endpoint_id", endpoint.ID.Hex(),
			"attempt", attempt.AttemptNumber,
			"outcome", outcome,
			"duration_ms", durationMS,
			"http_status", httpStatus,
		}
		if attemptErr != nil {
			attrs = append(attrs, "error_type", fmt.Sprintf("%T", attemptErr))
		}

		switch outcome {
		case "delivered":
			w.logger.Info("webhook delivery attempt completed", attrs...)
		default:
			w.logger.Warn("webhook delivery attempt completed", attrs...)
		}
	}()

	payload := webhookPayload{
		EventID:        event.ID.Hex(),
		Source:         event.Source,
		EventType:      event.EventType,
		Data:           event.Data,
		IdempotencyKey: event.IdempotencyKey,
		ReceivedAt:     event.ReceivedAt,
	}

	body, err := json.Marshal(payload)
	if err != nil {
		attemptErr = err
		return w.recordFailure(ctx, delivery, err.Error(), nil)
	}

	requestCtx, cancel := context.WithTimeout(ctx, w.config.RequestTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(requestCtx, http.MethodPost, endpoint.URL, bytes.NewReader(body))
	if err != nil {
		attemptErr = err
		return w.recordFailure(ctx, delivery, err.Error(), nil)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "Relay-Webhook/1.0")
	req.Header.Set("Idempotency-Key", event.IdempotencyKey)
	req.Header.Set("X-Relay-Event-ID", event.ID.Hex())

	if endpoint.SigningSecret != "" {
		signer, err := security.NewSigner(endpoint.SigningSecret)
		if err != nil {
			attemptErr = err
			return w.recordFailure(ctx, delivery, err.Error(), nil)
		}
		ts := security.TimestampNow()
		signature := signer.SignBody(ts, body)
		req.Header.Set(security.TimestampHeader, strconv.FormatInt(ts, 10))
		req.Header.Set(security.SignatureHeader, signature)
	}

	// Trace the call locally, without injecting trace headers into the
	// tenant's webhook or recording its URL, payload, or response body.
	_, call := tracing.Start(requestCtx, "POST webhook", trace.WithSpanKind(trace.SpanKindClient))
	start := time.Now()
	resp, err := w.client.Do(req)
	duration := time.Since(start).Seconds()
	deliveryDuration.WithLabelValues(delivery.EndpointID.Hex()).Observe(duration)
	if resp != nil && call.IsRecording() {
		call.SetAttributes(attribute.Int("http.response.status_code", resp.StatusCode))
	}
	tracing.End(call, err != nil || resp.StatusCode < 200 || resp.StatusCode >= 300)

	if err != nil {
		deliveryAttempts.WithLabelValues(delivery.EndpointID.Hex(), "error").Inc()
		if errors.Is(err, security.ErrBlockedDestination) {
			attemptErr = security.ErrBlockedDestination
			return w.recordTerminalFailure(ctx, delivery, "endpoint URL blocked by SSRF policy")
		}
		attemptErr = err
		return w.recordFailure(ctx, delivery, err.Error(), nil)
	}
	defer func() {
		// The response body is discarded; cleanup must not retry an already delivered webhook.
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		deliveryAttempts.WithLabelValues(delivery.EndpointID.Hex(), "success").Inc()
	} else {
		deliveryAttempts.WithLabelValues(delivery.EndpointID.Hex(), "failed").Inc()
	}

	httpStatus = resp.StatusCode
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))

	if resp.StatusCode < http.StatusOK || resp.StatusCode >= http.StatusMultipleChoices {
		attemptErr = fmt.Errorf("webhook returned HTTP %d", resp.StatusCode)
		return w.recordFailure(ctx, delivery, attemptErr.Error(), resp.Header.Values("Retry-After"))
	}

	outcome = "delivered"
	return w.recordSuccess(ctx, delivery)
}

func (w *Worker) releaseClaim(ctx context.Context, delivery Delivery, delay time.Duration) error {
	now := time.Now().UTC()

	set := bson.M{
		"status":     StatusPending,
		"updated_at": now,
	}
	if delay > 0 {
		set["next_attempt_at"] = now.Add(delay)
	}

	result, err := w.deliveries.UpdateOne(
		ctx,
		bson.M{"_id": delivery.ID, "tenant_id": delivery.TenantID, "status": StatusProcessing, "lease_token": delivery.LeaseToken},
		bson.M{
			"$set":   set,
			"$unset": bson.M{"lease_until": "", "lease_token": ""},
		},
	)
	if err != nil {
		return fmt.Errorf("release claimed delivery: %w", err)
	}
	_ = result
	return nil
}

func (w *Worker) recordSuccess(ctx context.Context, delivery Delivery) error {
	now := time.Now().UTC()

	result, err := w.deliveries.UpdateOne(
		ctx,
		bson.M{"_id": delivery.ID, "tenant_id": delivery.TenantID, "status": StatusProcessing, "lease_token": delivery.LeaseToken},
		bson.M{
			"$set": bson.M{
				"status":       StatusDelivered,
				"delivered_at": now,
				"updated_at":   now,
			},
			"$unset": bson.M{
				"lease_until":     "",
				"lease_token":     "",
				"next_attempt_at": "",
				"last_error":      "",
			},
		},
	)
	if err != nil {
		return fmt.Errorf("mark delivery delivered: %w", err)
	}
	if result.MatchedCount == 0 {
		return errors.New("mark delivery delivered: no longer owned by this lease")
	}

	w.aggregate(ctx, tenant.TenantID(delivery.TenantID), delivery.EventID)
	return nil
}

func (w *Worker) recordFailure(ctx context.Context, delivery Delivery, message string, retryAfterValues []string) error {
	now := time.Now().UTC()

	nextAttempt := delivery.Attempts + 1

	set := bson.M{
		"last_error": message,
		"attempts":   nextAttempt,
		"updated_at": now,
	}
	unset := bson.M{
		"lease_until": "",
		"lease_token": "",
	}

	terminal := nextAttempt >= delivery.MaxAttempts

	if terminal {
		set["status"] = StatusFailed
		set["failed_at"] = now
		unset["next_attempt_at"] = ""
	} else {
		set["status"] = StatusPending
		delay := w.retryDelay(nextAttempt)
		if requestedDelay, ok := parseRetryAfterValues(retryAfterValues, now); ok {
			delay = requestedDelay
		}
		set["next_attempt_at"] = now.Add(delay)
		if parent := tracing.Traceparent(ctx); parent != "" {
			set["traceparent"] = parent
		}
	}

	// The delivery state update must succeed even when the worker context
	// has been cancelled (SIGTERM, crash-drain). Without this, an
	// interrupted attempt leaves attempts == 0 and the next child
	// re-derives AttemptNumber == 1, producing duplicate attempt numbers.
	// The attempt-history write in processOne already uses a detached
	// context; this matches it, with the same 5s bound.
	writeCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	result, err := w.deliveries.UpdateOne(
		writeCtx,
		bson.M{"_id": delivery.ID, "tenant_id": delivery.TenantID, "status": StatusProcessing, "lease_token": delivery.LeaseToken},
		bson.M{"$set": set, "$unset": unset},
	)
	if err != nil {
		return fmt.Errorf("record delivery failure: %w", err)
	}
	if result.MatchedCount == 0 {
		return errors.New("record delivery failure: no longer owned by this lease")
	}

	if terminal {
		w.aggregate(ctx, tenant.TenantID(delivery.TenantID), delivery.EventID)
	} else if tracing.Enabled(ctx) {
		trace.SpanFromContext(ctx).AddEvent("retry.scheduled")
	}
	return nil
}

func (w *Worker) recordTerminalFailure(ctx context.Context, delivery Delivery, message string) error {
	now := time.Now().UTC()

	result, err := w.deliveries.UpdateOne(
		ctx,
		bson.M{"_id": delivery.ID, "tenant_id": delivery.TenantID, "status": StatusProcessing, "lease_token": delivery.LeaseToken},
		bson.M{
			"$set": bson.M{
				"status":     StatusFailed,
				"failed_at":  now,
				"updated_at": now,
				"last_error": message,
			},
			"$unset": bson.M{
				"lease_until":     "",
				"lease_token":     "",
				"next_attempt_at": "",
			},
		},
	)
	if err != nil {
		return fmt.Errorf("record terminal delivery failure: %w", err)
	}
	if result.MatchedCount == 0 {
		return errors.New("record terminal delivery failure: no longer owned by this lease")
	}

	w.aggregate(ctx, tenant.TenantID(delivery.TenantID), delivery.EventID)
	return nil
}

func (w *Worker) retryDelay(attempt int) time.Duration {
	delay := 2 * time.Second

	for i := 1; i < attempt && delay < 5*time.Minute; i++ {
		delay *= 2
	}

	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}

	jitter := time.Duration(rand.Int63n(int64(delay/4) + 1))
	return delay + jitter
}

const maxRetryAfterDelay = 5 * time.Minute

func parseRetryAfterValues(values []string, now time.Time) (time.Duration, bool) {
	if len(values) != 1 {
		return 0, false
	}
	return parseRetryAfter(values[0], now)
}

func parseRetryAfter(value string, now time.Time) (time.Duration, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false
	}

	secondsValue := true
	for _, char := range value {
		if char < '0' || char > '9' {
			secondsValue = false
			break
		}
	}
	if secondsValue {
		seconds, err := strconv.ParseUint(value, 10, 64)
		if err != nil || seconds > uint64(maxRetryAfterDelay/time.Second) {
			return maxRetryAfterDelay, true
		}
		return time.Duration(seconds) * time.Second, true
	}

	when, err := http.ParseTime(value)
	if err != nil || !when.After(now) {
		return 0, false
	}

	delay := when.Sub(now)
	if delay > maxRetryAfterDelay {
		delay = maxRetryAfterDelay
	}
	return delay, true
}
