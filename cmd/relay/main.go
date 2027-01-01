package main

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/config"
	"github.com/rajputomsingh/relay/internal/database"
	"github.com/rajputomsingh/relay/internal/delivery"
	"github.com/rajputomsingh/relay/internal/endpoints"
	"github.com/rajputomsingh/relay/internal/handlers"
	"github.com/rajputomsingh/relay/internal/lifecycle"
	"github.com/rajputomsingh/relay/internal/reconciler"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/rajputomsingh/relay/internal/tracing"

	_ "github.com/rajputomsingh/relay/docs"
	httpSwagger "github.com/swaggo/http-swagger"

	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

// version is the build version reported by GET /v1/health.
// Release builds set it with -ldflags "-X main.version=<version>".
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

// @securityDefinitions.apikey OperatorApiKeyAuth
// @in header
// @name Authorization
func main() {
	run((*http.Server).ListenAndServe)
}

func run(serve func(*http.Server) error) {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	})))

	cfg, err := config.Load()
	if err != nil {
		slog.Error("invalid configuration", "error", err)
		os.Exit(1)
	}

	slog.Info("effective security configuration",
		"environment", cfg.Environment,
		"signing_enabled", cfg.WebhookSigningSecret != "",
		"ssrf_guard_enabled", !cfg.AllowPrivateWebhookURLs,
		"webhook_configured", cfg.WebhookURL != "",
		"allow_private_webhook_urls", cfg.AllowPrivateWebhookURLs,
		"legacy_tenant_id_set", cfg.LegacyTenantIDValue != "",
		"operator_metrics_auth_enabled", cfg.RelayMetricsAPIKey != "",
	)

	ctx, cancel := signal.NotifyContext(
		context.Background(),
		os.Interrupt,
		syscall.SIGTERM,
	)
	defer cancel()

	connectCtx, connectCancel := context.WithTimeout(ctx, 10*time.Second)
	defer connectCancel()

	client, err := mongo.Connect(options.Client().ApplyURI(cfg.MongoURI))
	if err != nil {
		slog.Error("failed to initialize mongo client", "error", err)
		os.Exit(1)
	}

	if err := client.Ping(connectCtx, readpref.Primary()); err != nil {
		slog.Error("failed to ping mongo", "error", err)
		os.Exit(1)
	}

	db := client.Database(cfg.MongoDatabase)

	// Ensure required indexes exist. Non-fatal: readiness will fail
	// until the required indexes are created.
	indexCtx, indexCancel := context.WithTimeout(ctx, 30*time.Second)

	if err := database.EnsureMultiEndpointIndexes(indexCtx, db); err != nil {
		slog.Error("failed to ensure indexes", "error", err)
	}

	// Ensure the API-key hash index exists.
	apiKeysCollection := db.Collection("api_keys")
	if _, err := apiKeysCollection.Indexes().CreateOne(indexCtx, mongo.IndexModel{
		Keys:    bson.D{{Key: "key_hash", Value: 1}},
		Options: options.Index().SetUnique(true).SetName("uniq_key_hash"),
	}); err != nil {
		slog.Error("failed to ensure api_keys index", "error", err)
	}

	indexCancel()

	// Let Server.Shutdown drain in-flight requests independently of the
	// signal context used to stop workers and reconciliation.
	requestCtx := context.Background()
	if cfg.TracingEnabled {
		provider, err := tracing.NewProvider(ctx, cfg.OTLPEndpoint, cfg.TracingSampleRate)
		if err != nil {
			slog.Warn("could not initialize tracing, continuing without it")
		} else {
			requestCtx = tracing.WithProvider(requestCtx, provider)
			ctx = tracing.WithProvider(ctx, provider)
			defer func() {
				flushCtx, stop := context.WithTimeout(context.Background(), 3*time.Second)
				defer stop()
				if err := provider.Shutdown(flushCtx); err != nil {
					slog.Warn("could not flush traces during shutdown")
				}
			}()
		}
	}

	eventsCollection := db.Collection("events")
	endpointsCollection := db.Collection("endpoints")
	deliveriesCollection := db.Collection("deliveries")
	attemptsCollection := db.Collection("delivery_attempts")
	rateLimitsCollection := db.Collection("rate_limits")

	endpointStore := endpoints.NewStoreWithOptions(endpointsCollection,
		endpoints.StoreOptions{
			AllowPrivateWebhookURLs: cfg.AllowPrivateWebhookURLs,
		},
	)

	// Lifecycle aggregator is the sole writer of events.delivery_status.
	aggregator := lifecycle.NewAggregator(eventsCollection, deliveriesCollection)

	workerCfg := workerDeliveryConfig(cfg, rateLimitsCollection)

	worker := delivery.NewWorker(
		eventsCollection,
		endpointsCollection,
		deliveriesCollection,
		attemptsCollection,
		aggregator,
		workerCfg,
	)

	// Tenant-facing routes.
	tenantMux := http.NewServeMux()

	tenantMux.HandleFunc("/swagger/", httpSwagger.WrapHandler)

	healthHandler := handlers.NewHealthHandler(client).
		WithIndexChecker(database.NewIndexChecker(db)).
		WithWorker(worker, workerCfg.PollInterval).
		WithVersion(version)
	healthHandler.Register(tenantMux)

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
		fanout,
		aggregator,
	)
	eventsHandler.Register(tenantMux)

	eventsListHandler := handlers.NewEventsListHandler(eventsCollection)
	eventsListHandler.Register(tenantMux)

	inspectionHandler := handlers.NewInspectionHandler(
		eventsCollection,
		attemptsCollection,
		deliveriesCollection,
	)
	inspectionHandler.Register(tenantMux)

	endpointsHandler := handlers.NewEndpointsHandlerWithOptions(
		endpointStore,
		handlers.EndpointsHandlerOptions{
			AllowPrivateWebhookURLs: cfg.AllowPrivateWebhookURLs,
		},
	)
	endpointsHandler.Register(tenantMux)

	endpointHealthHandler := handlers.NewEndpointHealthHandler(
		endpointStore,
		deliveriesCollection,
		attemptsCollection,
	)
	endpointHealthHandler.Register(tenantMux)

	// Operator-only metrics route.
	// It is intentionally mounted outside the tenant middleware.
	metricsMux := http.NewServeMux()

	metricsHandler := handlers.NewMetricsHandler(
		eventsCollection,
		attemptsCollection,
		deliveriesCollection,
	).WithWorkerHealth(worker)
	metricsHandler.Register(metricsMux)

	// Legacy key stays active for existing installations. Mongo-backed
	// tenant-scoped keys are tried next. ChainResolver is first-success,
	// so legacy credentials continue to authenticate during migration.
	legacyResolver := auth.LegacyResolver{
		Key:    cfg.RelayAPIKey,
		Tenant: tenant.TenantID(cfg.LegacyTenantIDValue),
	}

	mongoResolver := auth.MongoResolver{
		Coll: apiKeysCollection,
	}

	var resolver auth.Resolver = auth.ChainResolver{
		legacyResolver,
		mongoResolver,
	}

	rootHandler := newHTTPHandler(
		tenantMux,
		metricsMux,
		resolver,
		cfg.RelayMetricsAPIKey,
	)

	server := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           rootHandler,
		BaseContext:       func(net.Listener) context.Context { return requestCtx },
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      15 * time.Second,
		IdleTimeout:       120 * time.Second,
	}

	recStore := reconciler.NewStore(db)
	recFanout := &reconcilerFanoutAdapter{fanout: fanout}
	rec := reconciler.New(
		recStore,
		recFanout,
		aggregator,
		reconciler.DefaultConfig,
		slog.Default(),
	)
	// Stop background database work before disconnecting the client.
	var background sync.WaitGroup
	background.Go(func() { worker.Run(ctx) })
	background.Go(func() { rec.Run(ctx) })
	background.Go(func() {
		metricsHandler.Run(ctx, time.Duration(cfg.MetricsRefreshSeconds)*time.Second)
	})

	// Start the HTTP server.
	go func() {
		slog.Info("starting HTTP server", "port", cfg.Port)

		if err := serve(server); err != nil &&
			!errors.Is(err, http.ErrServerClosed) {
			slog.Error("http server error", "error", err)
			cancel()
		}
	}()

	<-ctx.Done()
	slog.Info("shutting down gracefully...")

	shutdownCtx, shutdownCancel := context.WithTimeout(
		context.Background(),
		15*time.Second,
	)
	defer shutdownCancel()

	if err := server.Shutdown(shutdownCtx); err != nil {
		slog.Error("graceful shutdown failed", "error", err)
	}

	backgroundDone := make(chan struct{})
	go func() {
		background.Wait()
		close(backgroundDone)
	}()

	select {
	case <-backgroundDone:
	case <-shutdownCtx.Done():
		slog.Warn("timed out waiting for background loops", "error", shutdownCtx.Err())
	}

	if err := client.Disconnect(shutdownCtx); err != nil {
		slog.Warn("failed to disconnect mongo client", "error", err)
	}
	slog.Info("shutdown complete")
}

// workerDeliveryConfig maps environment-backed configuration onto
// the delivery worker.
func workerDeliveryConfig(
	cfg config.Config,
	rateLimitsCollection *mongo.Collection,
) delivery.Config {
	return delivery.Config{
		Logger:                  slog.Default(),
		Concurrency:             cfg.WorkerConcurrency,
		RequestTimeout:          10 * time.Second,
		PollInterval:            time.Duration(cfg.WorkerPollSeconds) * time.Second,
		LeaseDuration:           30 * time.Second,
		AllowPrivateWebhookURLs: cfg.AllowPrivateWebhookURLs,
		ClusterRateLimit:        cfg.ClusterRateLimit,
		RateLimitsCollection:    rateLimitsCollection,
	}
}

// reconcilerFanoutAdapter bridges the Reconciler interface to Fanout.
type reconcilerFanoutAdapter struct {
	fanout *delivery.Fanout
}

// FanOutEvent fans out with tenant scoping. The reconciler supplies
// the tenant from the persisted EventRecord.
func (a *reconcilerFanoutAdapter) FanOutEvent(
	ctx context.Context,
	tid tenant.TenantID,
	eventID bson.ObjectID,
	source string,
	eventType string,
) error {
	return a.fanout.CreateDeliveries(ctx, tid, eventID, source, eventType)
}

// newHTTPHandler composes the production router so tests exercise
// the real tenant/operator authentication boundary.
func newHTTPHandler(
	tenantHandler http.Handler,
	metricsHandler http.Handler,
	resolver auth.Resolver,
	operatorKey string,
) http.Handler {
	public := []string{
		"/healthz",
		"/readyz",
		"/v1/health",
		"/swagger/",
	}

	tenantAuth := auth.Middleware(resolver, public)
	operatorAuth := auth.OperatorMiddleware(operatorKey)

	rootMux := http.NewServeMux()

	rootMux.HandleFunc("GET /dashboard", serveDashboard)
	rootMux.Handle("/metrics", operatorAuth(metricsHandler))
	rootMux.Handle("/", tenantAuth(tenantHandler))

	return rootMux
}
