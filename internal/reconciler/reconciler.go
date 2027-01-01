package reconciler

import (
	"context"
	"log/slog"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/rajputomsingh/relay/internal/tracing"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
)

var (
	eventsHealed = promauto.NewCounter(prometheus.CounterOpts{
		Name: "relay_reconciler_events_healed_total",
		Help: "Total number of orphaned events healed by the reconciler",
	})

	deliveriesReset = promauto.NewCounter(prometheus.CounterOpts{
		Name: "relay_reconciler_deliveries_reset_total",
		Help: "Total number of stuck deliveries reset to pending by the reconciler",
	})

	fanoutRecovered = promauto.NewCounter(prometheus.CounterOpts{
		Name: "relay_reconciler_fanout_recovered_total",
		Help: "Total number of incomplete fan-out events recovered by the reconciler",
	})

	staleParentsRepaired = promauto.NewCounter(prometheus.CounterOpts{
		Name: "relay_reconciler_stale_parents_repaired_total",
		Help: "Total number of stale parent delivery_status values repaired by the reconciler",
	})

	reconcileDuration = promauto.NewHistogram(prometheus.HistogramOpts{
		Name:    "relay_reconciler_duration_seconds",
		Help:    "Time taken for a single reconcile pass",
		Buckets: prometheus.DefBuckets,
	})
)

// EventFanouter is the interface the reconciler uses to re-trigger fan-out.
type EventFanouter interface {
	FanOutEvent(ctx context.Context, tid tenant.TenantID, eventID bson.ObjectID, source, eventType string) error
}

// Config holds the tunable parameters for the reconciler.
type Config struct {
	Interval        time.Duration
	OrphanThreshold time.Duration
	// Deprecated: lease recovery now uses delivery.lease_until directly.
	StuckThreshold time.Duration
}

// DefaultConfig provides safe defaults.
var DefaultConfig = Config{
	Interval:        60 * time.Second,
	OrphanThreshold: 5 * time.Minute,
	StuckThreshold:  2 * time.Minute,
}

// Reconciler is the background worker that heals the database.
type Reconciler struct {
	store      *Store
	fanouter   EventFanouter
	aggregator *lifecycle.Aggregator
	config     Config
	logger     *slog.Logger
}

// New creates a new Reconciler.
func New(
	store *Store,
	fanouter EventFanouter,
	aggregator *lifecycle.Aggregator,
	cfg Config,
	logger *slog.Logger,
) *Reconciler {
	return &Reconciler{
		store:      store,
		fanouter:   fanouter,
		aggregator: aggregator,
		config:     cfg,
		logger:     logger,
	}
}

// Run starts the reconciler loop. It blocks until the context is cancelled.
func (r *Reconciler) Run(ctx context.Context) {
	r.logger.Info("reconciler started",
		"interval", r.config.Interval,
		"orphan_threshold", r.config.OrphanThreshold,
	)

	ticker := time.NewTicker(r.config.Interval)
	defer ticker.Stop()

	r.reconcile(ctx)

	for {
		select {
		case <-ctx.Done():
			r.logger.Info("reconciler stopping")
			return
		case <-ticker.C:
			r.reconcile(ctx)
		}
	}
}

// reconcile performs one full healing pass.
func (r *Reconciler) reconcile(ctx context.Context) {
	start := time.Now()
	defer func() {
		reconcileDuration.Observe(time.Since(start).Seconds())
	}()

	// 1. Heal expired delivery leases.
	resetCtx, reset := tracing.Start(ctx, "reconcile.leases")
	resetCount, err := r.store.ResetExpiredLeases(resetCtx, time.Now().UTC())
	if reset.IsRecording() {
		reset.SetAttributes(attribute.Int64("delivery.leases_reset", resetCount))
	}
	tracing.End(reset, err != nil)
	if err != nil {
		r.logger.Error("failed to reset expired delivery leases", "error", err)
	} else if resetCount > 0 {
		r.logger.Info("reset expired delivery leases to pending", "count", resetCount)
		deliveriesReset.Add(float64(resetCount))
	}

	// 2. Heal incomplete fan-out.
	fanoutThreshold := time.Now().UTC().Add(-r.config.OrphanThreshold)
	incompleteFanouts, err := r.store.FindIncompleteFanout(ctx, fanoutThreshold)
	if err != nil {
		r.logger.Error("failed to find incomplete fanout events", "error", err)
	} else if len(incompleteFanouts) > 0 {
		r.logger.Info("found incomplete fanout events, re-triggering fan-out", "count", len(incompleteFanouts))
		for _, evt := range incompleteFanouts {
			if err := r.recoverFanout(ctx, evt, "reconcile.incomplete"); err != nil {
				r.logger.Error("failed to re-fan-out incomplete event", "event_id", evt.ID.Hex(), "error", err)
			} else {
				fanoutRecovered.Inc()
			}
		}
	}

	// 3. Heal orphaned events.
	orphanThreshold := time.Now().UTC().Add(-r.config.OrphanThreshold)
	orphanedEvents, err := r.store.FindOrphanedEvents(ctx, orphanThreshold)
	if err != nil {
		r.logger.Error("failed to find orphaned events", "error", err)
	} else if len(orphanedEvents) > 0 {
		r.logger.Info("found orphaned events, triggering fan-out", "count", len(orphanedEvents))
		for _, evt := range orphanedEvents {
			if err := r.recoverFanout(ctx, evt, "reconcile.orphan"); err != nil {
				r.logger.Error("failed to fan-out orphaned event", "event_id", evt.ID.Hex(), "error", err)
			} else {
				eventsHealed.Inc()
			}
		}
	}

	// 4. Repair stale parent states.
	if r.aggregator != nil {
		repaired, err := r.repairStaleParents(ctx, time.Now().UTC())
		if err != nil {
			r.logger.Error("failed to repair stale parent states", "error", err)
		} else if repaired > 0 {
			r.logger.Info("repaired stale parent delivery_status", "count", repaired)
			staleParentsRepaired.Add(float64(repaired))
		}
	}

	r.logger.Debug("reconcile pass complete", "duration_ms", time.Since(start).Milliseconds())
}

func (r *Reconciler) recoverFanout(ctx context.Context, evt EventRecord, name string) error {
	ctx, span := recoverySpan(ctx, evt, name)
	err := r.fanouter.FanOutEvent(ctx, tenant.TenantID(evt.TenantID), evt.ID, evt.Source, evt.EventType)
	tracing.End(span, err != nil)
	return err
}

func recoverySpan(ctx context.Context, evt EventRecord, name string) (context.Context, trace.Span) {
	ctx, span := tracing.Start(ctx, name, trace.WithNewRoot())
	parent, _ := evt.Traceparent.StringValueOK()
	tracing.Link(ctx, parent)
	return ctx, span
}

// repairStaleParents finds events whose delivery_status is inconsistent with
// their child deliveries and re-runs the aggregator.
func (r *Reconciler) repairStaleParents(
	ctx context.Context,
	now time.Time,
) (int, error) {
	candidates, err := r.store.FindStaleParentStates(ctx, now)
	if err != nil {
		return 0, err
	}

	repaired := 0
	for _, evt := range candidates {
		if evt.TenantID == "" {
			r.logger.Error("cannot repair event without tenant",
				"event_id", evt.ID.Hex())
			continue
		}
		repairCtx, span := recoverySpan(ctx, evt, "reconcile.parent")
		err := r.aggregator.AggregateEvent(repairCtx, tenant.TenantID(evt.TenantID), evt.ID)
		tracing.End(span, err != nil)
		if err != nil {
			r.logger.Error("aggregation failed during stale-parent repair",
				"event_id", evt.ID.Hex(), "error_type", err)
			continue
		}
		repaired++
	}
	return repaired, nil
}
