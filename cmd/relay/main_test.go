package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/config"
	"github.com/rajputomsingh/relay/internal/tenant"
)

// TestNewHTTPHandlerAuthenticationBoundaries verifies the production router
// separates tenant and operator authentication at the HTTP status level.
func TestNewHTTPHandlerAuthenticationBoundaries(t *testing.T) {
	const (
		tenantKey   = "tenant-test-key-with-at-least-32-characters"
		operatorKey = "operator-test-key-with-at-least-32-characters"
	)

	tenantHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("tenant route"))
	})
	metricsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("metrics"))
	})

	resolver := auth.LegacyResolver{
		Key:    tenantKey,
		Tenant: tenant.TenantID("test-tenant"),
	}
	handler := newHTTPHandler(tenantHandler, metricsHandler, resolver, operatorKey)

	tests := []struct {
		name       string
		path       string
		token      string
		wantStatus int
	}{
		{"metrics rejects missing credentials", "/metrics", "", http.StatusUnauthorized},
		{"metrics rejects tenant key", "/metrics", tenantKey, http.StatusUnauthorized},
		{"metrics accepts operator key", "/metrics", operatorKey, http.StatusOK},
		{"tenant route rejects operator key", "/v1/events", operatorKey, http.StatusUnauthorized},
		{"tenant route accepts tenant key", "/v1/events", tenantKey, http.StatusOK},
		{"health route remains public", "/healthz", "", http.StatusOK},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tt.path, nil)
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d; body = %s", rec.Code, tt.wantStatus, rec.Body.String())
			}
		})
	}
}

// TestNewHTTPHandlerTenantContextInjection verifies that tenant routes
// receive a resolved tenant identity in the request context, while metrics
// requests do not.
func TestNewHTTPHandlerTenantContextInjection(t *testing.T) {
	const (
		tenantKey   = "tenant-test-key-with-at-least-32-characters"
		operatorKey = "operator-test-key-with-at-least-32-characters"
		wantTenant  = tenant.TenantID("test-tenant")
	)

	// Capture the tenant context observed by each handler.
	var tenantRouteTenant tenant.TenantID
	var tenantRouteOk bool
	var metricsRouteTenant tenant.TenantID
	var metricsRouteOk bool

	tenantHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		tenantRouteTenant, tenantRouteOk = tenant.FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})
	metricsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		metricsRouteTenant, metricsRouteOk = tenant.FromContext(r.Context())
		w.WriteHeader(http.StatusOK)
	})

	resolver := auth.LegacyResolver{
		Key:    tenantKey,
		Tenant: wantTenant,
	}
	handler := newHTTPHandler(tenantHandler, metricsHandler, resolver, operatorKey)

	// Tenant route must receive tenant context.
	req := httptest.NewRequest(http.MethodGet, "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+tenantKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("tenant route: status = %d, want 200", rec.Code)
	}
	if !tenantRouteOk {
		t.Fatalf("tenant route did not receive tenant context")
	}
	if tenantRouteTenant != wantTenant {
		t.Fatalf("tenant route got tenant %q, want %q", tenantRouteTenant, wantTenant)
	}

	// Metrics route must NOT receive tenant context.
	req = httptest.NewRequest(http.MethodGet, "/metrics", nil)
	req.Header.Set("Authorization", "Bearer "+operatorKey)
	rec = httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("metrics route: status = %d, want 200", rec.Code)
	}
	if metricsRouteOk {
		t.Fatalf("metrics route unexpectedly received tenant context: %q", metricsRouteTenant)
	}
}

// TestNewHTTPHandlerOperatorKeyRejectedOnTenantRoute verifies that the
// operator key cannot authenticate tenant routes. Both 401 and 503 are
// acceptable rejections: 401 means "invalid credential", 503 means
// "credential store temporarily unavailable". Neither grants access.
func TestNewHTTPHandlerOperatorKeyRejectedOnTenantRoute(t *testing.T) {
	const operatorKey = "operator-test-key-with-at-least-32-characters"

	tenantHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("tenant handler must not be reached with operator key")
	})
	metricsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})

	resolver := &errorResolver{err: auth.ErrAPIKeyStoreUnavailable}
	handler := newHTTPHandler(tenantHandler, metricsHandler, resolver, operatorKey)

	req := httptest.NewRequest(http.MethodGet, "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+operatorKey)
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusUnauthorized && rec.Code != http.StatusServiceUnavailable {
		t.Fatalf(
			"operator key on tenant route: got status %d, want 401 or 503; body = %s",
			rec.Code,
			rec.Body.String(),
		)
	}
}

// TestNewHTTPHandlerEmptyOperatorKeyFailsClosed verifies the fail-closed
// behavior of RELAY_METRICS_API_KEY. An empty operator key must never
// expose /metrics, regardless of what credentials are presented.
func TestNewHTTPHandlerEmptyOperatorKeyFailsClosed(t *testing.T) {
	const tenantKey = "tenant-test-key-with-at-least-32-characters"

	tenantHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	metricsHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("metrics handler must not be reached with empty operator config")
	})

	resolver := auth.LegacyResolver{
		Key:    tenantKey,
		Tenant: tenant.TenantID("test-tenant"),
	}
	handler := newHTTPHandler(tenantHandler, metricsHandler, resolver, "")

	cases := []struct {
		name   string
		header string
	}{
		{"no credentials", ""},
		{"arbitrary bearer", "Bearer anything"},
		{"tenant key", "Bearer " + tenantKey},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if tc.header != "" {
				req.Header.Set("Authorization", tc.header)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("status = %d, want 401", rec.Code)
			}
		})
	}
}

// errorResolver always returns the configured error. Used to simulate a
// MongoDB API-key store outage.
type errorResolver struct {
	err error
}

func (r *errorResolver) Resolve(_ context.Context, _ string) (tenant.TenantID, error) {
	return "", r.err
}

// The delivery worker rejects a non-positive poll interval, so the wiring
// from config to worker must always produce a positive duration.
func TestWorkerDeliveryConfigProducesValidWorkerConfig(t *testing.T) {
	tests := []struct {
		name         string
		pollSeconds  int
		concurrency  int
		wantInterval time.Duration
	}{
		{name: "default poll seconds", pollSeconds: 2, concurrency: 4, wantInterval: 2 * time.Second},
		{name: "explicit poll seconds", pollSeconds: 5, concurrency: 4, wantInterval: 5 * time.Second},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := config.Config{
				WorkerPollSeconds: tt.pollSeconds,
				WorkerConcurrency: tt.concurrency,
			}
			got := workerDeliveryConfig(cfg, nil)
			if got.PollInterval != tt.wantInterval {
				t.Errorf("PollInterval = %v, want %v", got.PollInterval, tt.wantInterval)
			}
			if got.PollInterval <= 0 {
				t.Errorf("PollInterval = %v, want positive", got.PollInterval)
			}
			if got.LeaseDuration <= got.RequestTimeout {
				t.Errorf("LeaseDuration = %v, want greater than RequestTimeout %v",
					got.LeaseDuration, got.RequestTimeout)
			}
			if got.Concurrency != tt.concurrency {
				t.Errorf("Concurrency = %d, want %d", got.Concurrency, tt.concurrency)
			}
		})
	}
}
