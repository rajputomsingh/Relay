package config

import (
	"context"
	"net/netip"
	"strings"
	"testing"
)

type stubConfigResolver struct {
	fn func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func (s stubConfigResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return s.fn(ctx, network, host)
}

func setValidEnvironment(t *testing.T) {
	t.Helper()

	values := map[string]string{
		"RELAY_TRACING_ENABLED":             "",
		"RELAY_TRACING_SAMPLE_RATE":         "",
		"RELAY_OTEL_EXPORTER_OTLP_ENDPOINT": "",

		"APP_ENV":                       "development",
		"PORT":                          "8080",
		"MONGODB_URI":                   "mongodb://localhost:27017",
		"MONGODB_DATABASE":              "relay",
		"RELAY_API_KEY":                 "0123456789abcdef0123456789abcdef",
		"RELAY_LEGACY_TENANT_ID":        "test-tenant",
		"RELAY_WEBHOOK_URL":             "",
		"RELAY_METRICS_REFRESH_SECONDS": "",
		"RELAY_WORKER_POLL_SECONDS":     "2",
		"RELAY_WORKER_CONCURRENCY":      "4",
		"RELAY_WEBHOOK_SIGNING_SECRET":  "",
		"RELAY_METRICS_API_KEY":         "metrics-operator-key-0123456789abcdef",
	}

	for key, value := range values {
		t.Setenv(key, value)
	}
}

func TestTracingConfig(t *testing.T) {
	setValidEnvironment(t)
	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.TracingEnabled || cfg.OTLPEndpoint != "http://localhost:4318" || cfg.TracingSampleRate != 0.1 {
		t.Fatal("unexpected tracing defaults")
	}

	t.Setenv("RELAY_TRACING_ENABLED", "true")
	t.Setenv("RELAY_OTEL_EXPORTER_OTLP_ENDPOINT", "https://collector:4318/prefix")
	for value, want := range map[string]float64{"0": 0, "0.25": 0.25, "1": 1} {
		t.Setenv("RELAY_TRACING_SAMPLE_RATE", value)
		cfg, err = Load()
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.TracingEnabled || cfg.OTLPEndpoint != "https://collector:4318/prefix" || cfg.TracingSampleRate != want {
			t.Fatalf("tracing configuration was not applied at rate %s", value)
		}
	}
}

func TestInvalidTracingConfig(t *testing.T) {
	for key, values := range map[string][]string{
		"RELAY_TRACING_ENABLED":     {"maybe"},
		"RELAY_TRACING_SAMPLE_RATE": {"-0.01", "1.01", "NaN", "+Inf", "many"},
		"RELAY_OTEL_EXPORTER_OTLP_ENDPOINT": {
			"ftp://collector", "collector:4318", "http://:4318", "http://name:private@collector",
			"https://collector?token=private", "https://collector#private",
		},
	} {
		for _, value := range values {
			t.Run(key+"/"+value, func(t *testing.T) {
				setValidEnvironment(t)
				t.Setenv("RELAY_TRACING_ENABLED", "true")
				t.Setenv(key, value)
				_, err := Load()
				if err == nil || !strings.Contains(err.Error(), key) || strings.Contains(err.Error(), "private") {
					t.Fatalf("want an error naming only the setting, got %v", err)
				}
			})
		}
	}
}

func TestLoadValidConfiguration(t *testing.T) {
	setValidEnvironment(t)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if cfg.Environment != "development" {
		t.Errorf("Environment = %q, want development", cfg.Environment)
	}
	if cfg.Port != "8080" {
		t.Errorf("Port = %q, want 8080", cfg.Port)
	}
	if cfg.MongoDatabase != "relay" {
		t.Errorf("MongoDatabase = %q, want relay", cfg.MongoDatabase)
	}
	if cfg.WorkerPollSeconds != 2 {
		t.Errorf("WorkerPollSeconds = %d, want 2", cfg.WorkerPollSeconds)
	}
	if cfg.WorkerConcurrency != 4 {
		t.Errorf("WorkerConcurrency = %d, want 4", cfg.WorkerConcurrency)
	}
}

func TestLoadDefaultsEmptyDatabaseName(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("MONGODB_DATABASE", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if cfg.MongoDatabase != "relay" {
		t.Errorf("MongoDatabase = %q, want relay", cfg.MongoDatabase)
	}
}

func TestLoadDefaultsWorkerConcurrency(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_WORKER_CONCURRENCY", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if cfg.WorkerConcurrency != 4 {
		t.Errorf(
			"WorkerConcurrency = %d, want default 4",
			cfg.WorkerConcurrency,
		)
	}
}

func TestMetricsRefreshSeconds(t *testing.T) {
	setValidEnvironment(t)
	for raw, want := range map[string]int{"": 15, " 1 ": 1, "300": 300} {
		t.Setenv("RELAY_METRICS_REFRESH_SECONDS", raw)
		cfg, err := Load()
		if err != nil || cfg.MetricsRefreshSeconds != want {
			t.Fatalf("refresh %q = %d, %v, want %d", raw, cfg.MetricsRefreshSeconds, err, want)
		}
	}
	for _, raw := range []string{"0", "-1", "301", "15s"} {
		t.Setenv("RELAY_METRICS_REFRESH_SECONDS", raw)
		if _, err := Load(); err == nil || !strings.Contains(err.Error(), "RELAY_METRICS_REFRESH_SECONDS") {
			t.Fatalf("expected refresh configuration error for %q, got %v", raw, err)
		}
	}
}

func TestLoadDefaultsWorkerPollSeconds(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_WORKER_POLL_SECONDS", "")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if cfg.WorkerPollSeconds != 2 {
		t.Errorf(
			"WorkerPollSeconds = %d, want default 2",
			cfg.WorkerPollSeconds,
		)
	}
}

func TestLoadAcceptsExplicitWorkerPollSeconds(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_WORKER_POLL_SECONDS", "5")

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if cfg.WorkerPollSeconds != 5 {
		t.Errorf("WorkerPollSeconds = %d, want 5", cfg.WorkerPollSeconds)
	}
}

func TestLoadWorkerConcurrencyBoundaries(t *testing.T) {
	tests := []struct {
		name  string
		value string
		want  int
	}{
		{name: "minimum accepted", value: "1", want: 1},
		{name: "maximum accepted", value: "32", want: 32},
		{name: "typical value", value: "8", want: 8},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setValidEnvironment(t)
			t.Setenv("RELAY_WORKER_CONCURRENCY", tt.value)

			cfg, err := Load()
			if err != nil {
				t.Fatalf("Load() returned unexpected error: %v", err)
			}
			if cfg.WorkerConcurrency != tt.want {
				t.Errorf(
					"WorkerConcurrency = %d, want %d",
					cfg.WorkerConcurrency,
					tt.want,
				)
			}
		})
	}
}

func TestLoadRejectsInvalidConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		change func()
	}{
		{
			name: "missing MongoDB URI",
			change: func() {
				t.Setenv("MONGODB_URI", "")
			},
		},
		{
			name: "invalid port text",
			change: func() {
				t.Setenv("PORT", "not-a-port")
			},
		},
		{
			name: "port below minimum",
			change: func() {
				t.Setenv("PORT", "0")
			},
		},
		{
			name: "port above maximum",
			change: func() {
				t.Setenv("PORT", "65536")
			},
		},
		{
			name: "API key too short",
			change: func() {
				t.Setenv("RELAY_API_KEY", "short")
				t.Setenv("RELAY_LEGACY_TENANT_ID", "test-tenant")
			},
		},
		{
			name: "invalid environment",
			change: func() {
				t.Setenv("APP_ENV", "staging")
			},
		},
		{
			name: "malformed webhook URL",
			change: func() {
				t.Setenv("RELAY_WEBHOOK_URL", "not-a-url")
			},
		},
		{
			name: "unsupported webhook scheme",
			change: func() {
				t.Setenv("RELAY_WEBHOOK_URL", "ftp://example.com/hook")
			},
		},
		{
			name: "webhook URL contains credentials",
			change: func() {
				t.Setenv("RELAY_WEBHOOK_URL", "https://user:pass@example.com/hook")
			},
		},
		{
			name: "production webhook requires HTTPS",
			change: func() {
				t.Setenv("APP_ENV", "production")
				t.Setenv("RELAY_WEBHOOK_URL", "http://example.com/hook")
			},
		},
		{
			name: "poll interval below minimum",
			change: func() {
				t.Setenv("RELAY_WORKER_POLL_SECONDS", "0")
			},
		},
		{
			name: "poll interval above maximum",
			change: func() {
				t.Setenv("RELAY_WORKER_POLL_SECONDS", "61")
			},
		},
		{
			name: "invalid poll interval text",
			change: func() {
				t.Setenv("RELAY_WORKER_POLL_SECONDS", "invalid")
			},
		},
		{
			name: "concurrency below minimum",
			change: func() {
				t.Setenv("RELAY_WORKER_CONCURRENCY", "0")
			},
		},
		{
			name: "concurrency above maximum",
			change: func() {
				t.Setenv("RELAY_WORKER_CONCURRENCY", "33")
			},
		},
		{
			name: "invalid concurrency text",
			change: func() {
				t.Setenv("RELAY_WORKER_CONCURRENCY", "invalid")
			},
		},
		{
			name: "negative concurrency",
			change: func() {
				t.Setenv("RELAY_WORKER_CONCURRENCY", "-1")
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setValidEnvironment(t)
			tt.change()

			if _, err := Load(); err == nil {
				t.Fatal("Load() expected an error, got nil")
			}
		})
	}
}

func TestLoadAcceptsHTTPSWebhookInProduction(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("RELAY_WEBHOOK_URL", "https://example.com/webhook")
	// Phase 6 policy: production with a webhook URL requires a signing
	// secret. Provide one so this test exercises the HTTPS-accepted path.
	t.Setenv(
		"RELAY_WEBHOOK_SIGNING_SECRET",
		"0123456789abcdef0123456789abcdef",
	)

	if _, err := Load(); err != nil {
		t.Fatalf("Load() rejected valid production configuration: %v", err)
	}
}

func TestLoadRejectsInvalidSigningConfiguration(t *testing.T) {
	tests := []struct {
		name   string
		change func()
	}{
		{
			name: "signing secret too short",
			change: func() {
				t.Setenv("RELAY_WEBHOOK_URL", "https://example.com/hook")
				t.Setenv("RELAY_WEBHOOK_SIGNING_SECRET", "short")
			},
		},
		{
			name: "signing secret without webhook URL",
			change: func() {
				t.Setenv("RELAY_WEBHOOK_URL", "")
				t.Setenv(
					"RELAY_WEBHOOK_SIGNING_SECRET",
					"0123456789abcdef0123456789abcdef",
				)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setValidEnvironment(t)
			tt.change()

			if _, err := Load(); err == nil {
				t.Fatal("Load() expected an error, got nil")
			}
		})
	}
}

func TestLoadAcceptsValidSigningConfiguration(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_WEBHOOK_URL", "https://example.com/hook")
	t.Setenv(
		"RELAY_WEBHOOK_SIGNING_SECRET",
		"0123456789abcdef0123456789abcdef",
	)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}
	if cfg.WebhookSigningSecret == "" {
		t.Fatal("expected signing secret to be loaded")
	}
}

func TestLoadRejectsPrivateWebhookURL(t *testing.T) {
	tests := []struct {
		name string
		url  string
	}{
		{name: "loopback IPv4", url: "https://127.0.0.1/hook"},
		{name: "loopback IPv6", url: "https://[::1]/hook"},
		{name: "RFC1918 10.x", url: "https://10.0.0.5/hook"},
		{name: "RFC1918 172.16.x", url: "https://172.16.0.1/hook"},
		{name: "RFC1918 192.168.x", url: "https://192.168.1.1/hook"},
		{name: "link-local", url: "https://169.254.169.254/hook"},
		{name: "unspecified 0.0.0.0", url: "https://0.0.0.0/hook"},
		{name: "IPv4-mapped IPv6 loopback", url: "https://[::ffff:127.0.0.1]/hook"},
		{name: "localhost hostname", url: "http://localhost:8080/hook"},
		{name: "GCP metadata hostname", url: "http://metadata.google.internal/computeMetadata/v1/"},
		{name: "internal domain suffix", url: "https://webhook.corp.internal/hook"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			setValidEnvironment(t)
			t.Setenv("RELAY_WEBHOOK_URL", tt.url)

			if _, err := Load(); err == nil {
				t.Fatalf("Load() accepted private URL %q, expected error", tt.url)
			}
		})
	}
}

func TestLoadRejectsWebhookURLResolvingToPrivateIP(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_WEBHOOK_URL", "https://internal.corp.example.com/hook")

	resolver := stubConfigResolver{
		fn: func(context.Context, string, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr("10.0.2.15")}, nil
		},
	}

	if _, err := loadWithResolver(resolver); err == nil {
		t.Fatal("loadWithResolver() accepted hostname resolving to private IP")
	}

	t.Setenv("RELAY_WEBHOOK_URL_ALLOW_PRIVATE", "true")
	if _, err := loadWithResolver(resolver); err != nil {
		t.Fatalf("loadWithResolver() rejected private URL with ALLOW_PRIVATE=true: %v", err)
	}
}

func TestLoadAcceptsPrivateWebhookURLWhenAllowed(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_WEBHOOK_URL", "https://127.0.0.1/hook")
	t.Setenv("RELAY_WEBHOOK_URL_ALLOW_PRIVATE", "true")

	if _, err := Load(); err != nil {
		t.Fatalf("Load() rejected private URL with allow_private: %v", err)
	}
}

func TestLoadRejectsProductionWebhookWithoutSigning(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("RELAY_WEBHOOK_URL", "https://example.com/hook")
	t.Setenv("RELAY_WEBHOOK_SIGNING_SECRET", "")

	if _, err := Load(); err == nil {
		t.Fatal("Load() accepted production webhook without signing secret")
	}
}

func TestLoadAcceptsProductionWebhookWithSigning(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("APP_ENV", "production")
	t.Setenv("RELAY_WEBHOOK_URL", "https://example.com/hook")
	t.Setenv("RELAY_WEBHOOK_SIGNING_SECRET", "0123456789abcdef0123456789abcdef")

	if _, err := Load(); err != nil {
		t.Fatalf("Load() rejected valid production config: %v", err)
	}
}

// ---------------------------------------------------------------
// PR #172: legacy tenant mapping (RFC #76)
// ---------------------------------------------------------------

func TestLoadRequiresLegacyTenantIDWhenAPIKeySet(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_LEGACY_TENANT_ID", "")

	_, err := Load()
	if err == nil {
		t.Fatal("expected error when RELAY_API_KEY set without RELAY_LEGACY_TENANT_ID")
	}
	if !strings.Contains(err.Error(), "RELAY_LEGACY_TENANT_ID") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadAcceptsLegacyTenantID(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_LEGACY_TENANT_ID", "legacy")

	cfg, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.LegacyTenantIDValue != "legacy" {
		t.Fatalf("LegacyTenantIDValue = %q, want legacy", cfg.LegacyTenantIDValue)
	}
}

func TestLoadAcceptsMetricsOperatorKey(t *testing.T) {
	setValidEnvironment(t)

	const metricsKey = "metrics-operator-key-0123456789abcdef"
	t.Setenv("RELAY_METRICS_API_KEY", metricsKey)

	cfg, err := Load()
	if err != nil {
		t.Fatalf("Load() returned unexpected error: %v", err)
	}

	if cfg.RelayMetricsAPIKey != metricsKey {
		t.Fatalf(
			"RelayMetricsAPIKey = %q, want configured metrics key",
			cfg.RelayMetricsAPIKey,
		)
	}
}

func TestLoadRejectsMetricsKeyMatchingTenantKey(t *testing.T) {
	setValidEnvironment(t)
	const sharedKey = "shared-operator-and-tenant-key-0123456789"
	t.Setenv("RELAY_API_KEY", sharedKey)
	t.Setenv("RELAY_METRICS_API_KEY", sharedKey)

	_, err := Load()
	if err == nil {
		t.Fatal("Load() accepted the tenant key as the metrics operator key")
	}
	if !strings.Contains(err.Error(), "RELAY_METRICS_API_KEY must differ from RELAY_API_KEY") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadRejectsMissingMetricsOperatorKey(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_METRICS_API_KEY", "")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() accepted missing RELAY_METRICS_API_KEY")
	}

	if !strings.Contains(err.Error(), "RELAY_METRICS_API_KEY") {
		t.Fatalf("unexpected error: %v", err)
	}
}

func TestLoadRejectsShortMetricsOperatorKey(t *testing.T) {
	setValidEnvironment(t)
	t.Setenv("RELAY_METRICS_API_KEY", "short")

	_, err := Load()
	if err == nil {
		t.Fatal("Load() accepted a short metrics operator key")
	}

	if !strings.Contains(err.Error(), "RELAY_METRICS_API_KEY") {
		t.Fatalf("unexpected error: %v", err)
	}
}
