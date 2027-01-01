package config

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"os"
	"strconv"
	"strings"

	"github.com/joho/godotenv"
	"github.com/rajputomsingh/relay/internal/security"
)

type Config struct {
	Environment           string
	Port                  string
	MongoURI              string
	MongoDatabase         string
	RelayAPIKey           string
	RelayMetricsAPIKey    string
	MetricsRefreshSeconds int
	WebhookURL            string
	WorkerPollSeconds     int
	WorkerConcurrency     int
	WebhookSigningSecret  string
	TracingEnabled        bool
	OTLPEndpoint          string
	TracingSampleRate     float64

	// AllowPrivateWebhookURLs permits RFC 1918, loopback, link-local, and
	// internal endpoint destinations across bootstrap validation, endpoint
	// create/update, claim-time checks, and outbound delivery. It is a global
	// switch that widens the trust boundary for every tenant endpoint.
	// Default false.
	AllowPrivateWebhookURLs bool

	// ClusterRateLimit enables MongoDB-backed per-endpoint rate limiting
	// shared across Relay instances. When false (default), rate limiting
	// is process-local: each instance enforces the configured rate
	// independently, so N instances can reach N times the limit.
	ClusterRateLimit bool

	// LegacyTenantIDValue is the explicit tenant mapping for the legacy
	// RELAY_API_KEY. Required when RELAY_API_KEY is set.
	LegacyTenantIDValue string
}

func Load() (Config, error) {
	return loadWithResolver(nil)
}

func loadWithResolver(resolver security.Resolver) (Config, error) {
	// .env is a local-development fallback. Existing process environment
	// variables take precedence over values in the file.
	if err := godotenv.Load(); err != nil &&
		!errors.Is(err, os.ErrNotExist) {
		return Config{}, fmt.Errorf("failed to load .env file: %w", err)
	}

	cfg := Config{
		Environment:         getEnv("APP_ENV", "development"),
		Port:                getEnv("PORT", "8080"),
		MongoURI:            strings.TrimSpace(os.Getenv("MONGODB_URI")),
		MongoDatabase:       getEnv("MONGODB_DATABASE", "relay"),
		RelayAPIKey:         strings.TrimSpace(os.Getenv("RELAY_API_KEY")),
		RelayMetricsAPIKey:  strings.TrimSpace(os.Getenv("RELAY_METRICS_API_KEY")),
		WebhookURL:          strings.TrimSpace(os.Getenv("RELAY_WEBHOOK_URL")),
		LegacyTenantIDValue: strings.TrimSpace(os.Getenv("RELAY_LEGACY_TENANT_ID")),
	}

	port, err := strconv.Atoi(cfg.Port)
	if err != nil || port < 1 || port > 65535 {
		return Config{}, errors.New("PORT must be between 1 and 65535")
	}

	if cfg.MongoURI == "" {
		return Config{}, errors.New("MONGODB_URI is required")
	}

	if cfg.MongoDatabase == "" {
		return Config{}, errors.New("MONGODB_DATABASE is required")
	}

	if len(cfg.RelayAPIKey) < 32 {
		return Config{}, errors.New(
			"RELAY_API_KEY must contain at least 32 characters",
		)
	}

	if cfg.LegacyTenantIDValue == "" {
		return Config{}, errors.New(
			"RELAY_LEGACY_TENANT_ID must be set when RELAY_API_KEY is configured (RFC #76)",
		)
	}

	if len(cfg.RelayMetricsAPIKey) < 32 {
		return Config{}, errors.New(
			"RELAY_METRICS_API_KEY must contain at least 32 characters",
		)
	}

	if cfg.RelayMetricsAPIKey == cfg.RelayAPIKey {
		return Config{}, errors.New(
			"RELAY_METRICS_API_KEY must differ from RELAY_API_KEY",
		)
	}

	if cfg.Environment != "development" &&
		cfg.Environment != "test" &&
		cfg.Environment != "production" {
		return Config{}, errors.New("invalid APP_ENV value")
	}

	// SSRF defense: private destination addresses are disabled by default.
	allowPrivate, err := strconv.ParseBool(
		getEnv("RELAY_WEBHOOK_URL_ALLOW_PRIVATE", "false"),
	)
	if err != nil {
		return Config{}, errors.New(
			"RELAY_WEBHOOK_URL_ALLOW_PRIVATE must be true or false",
		)
	}
	cfg.AllowPrivateWebhookURLs = allowPrivate

	// Cluster-wide rate limiting is disabled by default: each Relay
	// instance enforces the per-endpoint rate independently.
	clusterRateLimit, err := strconv.ParseBool(
		getEnv("RELAY_CLUSTER_RATE_LIMIT", "false"),
	)
	if err != nil {
		return Config{}, errors.New(
			"RELAY_CLUSTER_RATE_LIMIT must be true or false",
		)
	}
	cfg.ClusterRateLimit = clusterRateLimit

	cfg.TracingEnabled, err = strconv.ParseBool(getEnv("RELAY_TRACING_ENABLED", "false"))
	if err != nil {
		return Config{}, errors.New("RELAY_TRACING_ENABLED must be true or false")
	}
	cfg.OTLPEndpoint = getEnv("RELAY_OTEL_EXPORTER_OTLP_ENDPOINT", "http://localhost:4318")
	collector, err := url.Parse(cfg.OTLPEndpoint)
	if err != nil || collector.Hostname() == "" || (collector.Scheme != "http" && collector.Scheme != "https") ||
		collector.User != nil || strings.ContainsAny(cfg.OTLPEndpoint, "?#") {
		return Config{}, errors.New("RELAY_OTEL_EXPORTER_OTLP_ENDPOINT must be an HTTP(S) base URL without credentials, query or fragment")
	}
	cfg.TracingSampleRate, err = strconv.ParseFloat(getEnv("RELAY_TRACING_SAMPLE_RATE", "0.1"), 64)
	if err != nil || math.IsNaN(cfg.TracingSampleRate) || cfg.TracingSampleRate < 0 || cfg.TracingSampleRate > 1 {
		return Config{}, errors.New("RELAY_TRACING_SAMPLE_RATE must be between 0 and 1")
	}

	// Destination URL validation.
	if cfg.WebhookURL != "" {
		u, err := url.ParseRequestURI(cfg.WebhookURL)
		if err != nil ||
			u.Hostname() == "" ||
			(u.Scheme != "https" && u.Scheme != "http") ||
			u.User != nil {
			return Config{}, errors.New(
				"RELAY_WEBHOOK_URL must be an absolute HTTP(S) URL without user information",
			)
		}

		if cfg.Environment == "production" && u.Scheme != "https" {
			return Config{}, errors.New(
				"RELAY_WEBHOOK_URL must use HTTPS in production",
			)
		}

		if !cfg.AllowPrivateWebhookURLs {
			if err := security.ValidateDestinationURL(
				context.Background(),
				u,
				security.DestinationOptions{
					AllowPrivate: false,
					Resolver:     resolver,
				},
			); err != nil {
				return Config{}, errors.New(
					"RELAY_WEBHOOK_URL resolves to a private, loopback, or link-local address; " +
						"set RELAY_WEBHOOK_URL_ALLOW_PRIVATE=true to allow this",
				)
			}
		}
	}

	cfg.MetricsRefreshSeconds, err = strconv.Atoi(getEnv("RELAY_METRICS_REFRESH_SECONDS", "15"))
	if err != nil || cfg.MetricsRefreshSeconds < 1 || cfg.MetricsRefreshSeconds > 300 {
		return Config{}, errors.New("RELAY_METRICS_REFRESH_SECONDS must be between 1 and 300")
	}

	cfg.WorkerPollSeconds, err = strconv.Atoi(
		getEnv("RELAY_WORKER_POLL_SECONDS", "2"),
	)
	if err != nil ||
		cfg.WorkerPollSeconds < 1 ||
		cfg.WorkerPollSeconds > 60 {
		return Config{}, errors.New(
			"RELAY_WORKER_POLL_SECONDS must be between 1 and 60",
		)
	}

	cfg.WorkerConcurrency, err = strconv.Atoi(
		getEnv("RELAY_WORKER_CONCURRENCY", "4"),
	)
	if err != nil ||
		cfg.WorkerConcurrency < 1 ||
		cfg.WorkerConcurrency > 32 {
		return Config{}, errors.New(
			"RELAY_WORKER_CONCURRENCY must be between 1 and 32",
		)
	}

	cfg.WebhookSigningSecret = strings.TrimSpace(
		os.Getenv("RELAY_WEBHOOK_SIGNING_SECRET"),
	)

	if cfg.WebhookSigningSecret != "" {
		if len(cfg.WebhookSigningSecret) < 32 {
			return Config{}, errors.New(
				"RELAY_WEBHOOK_SIGNING_SECRET must contain at least 32 characters",
			)
		}

		if cfg.WebhookURL == "" {
			return Config{}, errors.New(
				"RELAY_WEBHOOK_SIGNING_SECRET requires RELAY_WEBHOOK_URL",
			)
		}
	}

	// Production requires signing when a webhook URL is configured.
	if cfg.Environment == "production" &&
		cfg.WebhookURL != "" &&
		cfg.WebhookSigningSecret == "" {
		return Config{}, errors.New(
			"RELAY_WEBHOOK_SIGNING_SECRET is required in production when RELAY_WEBHOOK_URL is set",
		)
	}

	return cfg, nil
}

func getEnv(key, fallback string) string {
	if value := strings.TrimSpace(os.Getenv(key)); value != "" {
		return value
	}
	return fallback
}
