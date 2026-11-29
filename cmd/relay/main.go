package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/rajputomsingh/relay/internal/lifecycle"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/config"
	"github.com/rajputomsingh/relay/internal/database"
	"github.com/rajputomsingh/relay/internal/delivery"
	"github.com/rajputomsingh/relay/internal/endpoints"
	"github.com/rajputomsingh/relay/internal/handlers"
	"github.com/rajputomsingh/relay/internal/reconciler"
	"github.com/rajputomsingh/relay/internal/tenant"

	_ "github.com/rajputomsingh/relay/docs"
	httpSwagger "github.com/swaggo/http-swagger"
)

// version is the build version reported by GET /v1/health. Release builds
// set it with -ldflags "-X main.version=<version>".
var version = "dev"

// @title Relay API
// @version 1.0
// @description Reliable webhook delivery infrastructure.
// @termsOfService http://swagger.io/terms/

// @contact.name Relay Support
// @contact.url https://github.com/rajputomsingh/Relay

// @license.name Apache 2.0
// @license.url http://www.apache.org/licenses/LICENSE-2.0.html

// @host localhost:8080
// @BasePath /
// @securityDefinitions.apikey ApiKeyAuth
// @in header
// @name Authorization
func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	cfg, err := config.Load()
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	// Effective security configuration - logged so operators can verify
	// what is actually active without inspecting env vars or code.
	slog.Info("effective security configuration",
		"environment", cfg.Environment,
		"signing_enabled", cfg.WebhookSigningSecret != "",
		"ssrf_guard_enabled", !cfg.AllowPrivateWebhookURLs,
		"webhook_configured", cfg.WebhookURL != "",
		"allow_private_webhook_urls", cfg.AllowPrivateWebhookURLs,
		"legacy_tenant_id_set", cfg.LegacyTenantIDValue != "",
	)

	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer cancel()

	// Connect to MongoDB
	connectCtx, connectCancel := context.WithTimeout(ctx, 10*time.Second)
	defer connectCancel()

	client, err := mongo.Connect(options.Client().ApplyURI(cfg.MongoURI))
	if err != nil {
		slog.Error("failed to initialize mongo client", "error", err)
		os.Exit(1)
	}
	defer func() {
		if err := client.Disconnect(context.Background()); err != nil {
			slog.Warn("failed to disconnect mongo client", "error", err)
		}
	}()

	if err := client.Ping(connectCtx, readpref.Primary()); err != nil {
		slog.Error("failed to ping mongo", "error", err)
		os.Exit(1)
	}

	db := client.Database(cfg.MongoDatabase)

	// Ensure required indexes exist. Non-fatal: Relay logs and continues,
	// but readiness will fail until indexes are created.
	indexCtx, indexCancel := context.WithTimeout(ctx, 30*time.Second)
	if err := database.EnsureMultiEndpointIndexes(indexCtx, db); err != nil {
		slog.Error("failed to ensure indexes", "error", err)
	}

	// PR #172: api_keys collection + unique index on key_hash.
	apiKeysCollection := db.Collection("api_keys")
	if _, err := apiKeysCollection.Indexes().CreateOne(indexCtx, mongo.IndexModel{
		Keys:    bson.D{{Key: "key_hash", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("uniq_key_hash"),
	}); err != nil {
		slog.Error("failed to ensure api_keys index", "error", err)
	}
	indexCancel()

	eventsCollection := db.Collection("events")
	endpointsCollection := db.Collection("endpoints")
	deliveriesCollection := db.Collection("deliveries")
	attemptsCollection := db.Collection("delivery_attempts")

	endpointStore := endpoints.NewStore(endpointsCollection)

	// Lifecycle aggregator is the sole writer of events.delivery_status.
	aggregator := lifecycle.NewAggregator(eventsCollection, deliveriesCollection)

	// Construct the delivery worker
	worker := delivery.NewWorker(
		eventsCollection,
		endpointsCollection,
		deliveriesCollection,
		attemptsCollection,
		aggregator,
		workerDeliveryConfig(cfg),
	)

	// Register HTTP handlers.
	mux := http.NewServeMux()

	mux.HandleFunc("/swagger/", httpSwagger.WrapHandler)

	healthHandler := handlers.NewHealthHandler(client).
		WithIndexChecker(database.NewIndexChecker(db)).
		WithWorker(worker, workerDeliveryConfig(cfg).PollInterval).
		WithVersion(version)
	healthHandler.Register(mux)

	fanout := delivery.NewFanout(
		eventsCollection,
		endpointsCollection,
		deliveriesCollection,
		aggregator,
		slog.Default(),
	)
	eventsHandler := handlers.NewEventsHandler(
		eventsCollection,
		deliveriesCollection,
		cfg.RelayAPIKey,
		fanout,
		aggregator,
	)
	eventsHandler.Register(mux)

	eventsListHandler := handlers.NewEventsListHandler(
		eventsCollection,
		cfg.RelayAPIKey,
	)
	eventsListHandler.Register(mux)

	inspectionHandler := handlers.NewInspectionHandler(
		eventsCollection,
		attemptsCollection,
		deliveriesCollection,
		cfg.RelayAPIKey,
	)

	metricsHandler := handlers.NewMetricsHandler(
		eventsCollection,
		attemptsCollection,
		deliveriesCollection,
		cfg.RelayAPIKey,
	).WithWorkerHealth(worker)
	metricsHandler.Register(mux)
	inspectionHandler.Register(mux)

	endpointsHandler := handlers.NewEndpointsHandler(endpointStore, cfg.RelayAPIKey)
	endpointsHandler.Register(mux)

	endpointHealthHandler := handlers.NewEndpointHealthHandler(
		endpointStore,
		deliveriesCollection,
		attemptsCollection,
	)
	endpointHealthHandler.Register(mux)

	// PR #172: trusted tenant resolution in front of all protected routes.
	// Handlers still receive cfg.RelayAPIKey for now (belt-and-suspenders);
	// a later PR removes the per-handler checks once Mongo keys are live.
	legacyResolver := auth.LegacyResolver{
		Key:    cfg.RelayAPIKey,
		Tenant: tenant.TenantID(cfg.LegacyTenantIDValue),
	}

	var resolver auth.Resolver = legacyResolver

	// Phase 2 intentionally uses only the legacy resolver.
	// Mongo-backed key authentication is deferred to #173 because:
	//   - no key-issuance path exists yet (no way to mint a record)
	//   - handlers still enforce cfg.RelayAPIKey and would 401 any
	//     valid Mongo key until they are removed
	//
	// #173 must wire this and remove handler checks in the same
	// commit - dual-auth mismatch otherwise.
	//   resolver = auth.ChainResolver{
	//       legacyResolver,
	//       auth.MongoResolver{Coll: apiKeysCollection},
	//   }

	public := []string{
		"/healthz",
		"/readyz",
		"/v1/health",
		"/swagger/",
	}
	authMiddleware := auth.Middleware(resolver, public)

	server := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           authMiddleware(mux),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	// Start the delivery worker loop
	go worker.Run(ctx)

	// Start the reconciler loop
	recStore := reconciler.NewStore(db)
	recFanout := &reconcilerFanoutAdapter{fanout: fanout}
	rec := reconciler.New(recStore, recFanout, aggregator, reconciler.DefaultConfig, slog.Default())
	go rec.Run(ctx)

	// Start the HTTP server
	go func() {
		slog.Info("starting HTTP server", "port", cfg.Port)
		if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			slog.Error("http server error", "error", err)
			cancel()
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down gracefully...")

	shutdownCtx, shutdownCancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "error", err)
	}

	slog.Info("shutdown complete")
}

// workerDeliveryConfig maps the environment-backed configuration onto
// the delivery worker. PollInterval must be a positive duration and
// LeaseDuration must exceed RequestTimeout, otherwise the worker's
// config validation rejects it and no deliveries are ever polled.
func workerDeliveryConfig(cfg config.Config) delivery.Config {
	return delivery.Config{
		Logger:         slog.Default(),
		Concurrency:    cfg.WorkerConcurrency,
		RequestTimeout: 10 * time.Second,
		PollInterval:   time.Duration(cfg.WorkerPollSeconds) * time.Second,
		LeaseDuration:  30 * time.Second,
	}
}

// reconcilerFanoutAdapter bridges the Reconciler's interface to the existing Fanout object.
type reconcilerFanoutAdapter struct {
	fanout *delivery.Fanout
}

// FanOutEvent fans out with tenant scoping. The reconciler supplies the
// tenant from the persisted EventRecord (no request context available).
func (a *reconcilerFanoutAdapter) FanOutEvent(ctx context.Context, tid tenant.TenantID, eventID bson.ObjectID, source, eventType string) error {
	return a.fanout.CreateDeliveries(ctx, tid, eventID, source, eventType)
}
