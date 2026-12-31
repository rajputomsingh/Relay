package main

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/tenant"
)

func TestDashboardAndTenantAPIBoundary(t *testing.T) {
	const key = "tenant-test-key"
	tenantHandler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if _, ok := tenant.FromContext(r.Context()); !ok {
			t.Error("authenticated request missing tenant")
		}
		w.WriteHeader(http.StatusOK)
	})
	handler := newHTTPHandler(tenantHandler, http.NotFoundHandler(),
		auth.LegacyResolver{Key: key, Tenant: "test-tenant"}, "")

	for _, tt := range []struct {
		name, method, path, token string
		status                    int
	}{
		{"public dashboard", "GET", "/dashboard", "", http.StatusOK},
		{"list requires key", "GET", "/v1/endpoints", "", http.StatusUnauthorized},
		{"health requires key", "GET", "/v1/endpoints/123/health", "", http.StatusUnauthorized},
		{"invalid key rejected", "GET", "/v1/endpoints", "wrong", http.StatusUnauthorized},
		{"list accepts key", "GET", "/v1/endpoints", key, http.StatusOK},
		{"health accepts key", "GET", "/v1/endpoints/123/health", key, http.StatusOK},
		{"other dashboard paths remain protected", "GET", "/dashboard/other", "", http.StatusUnauthorized},
		{"dashboard writes remain protected", "POST", "/dashboard", "", http.StatusUnauthorized},
	} {
		t.Run(tt.name, func(t *testing.T) {
			req := httptest.NewRequest(tt.method, tt.path, nil)
			if tt.token != "" {
				req.Header.Set("Authorization", "Bearer "+tt.token)
			}
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, req)
			if rec.Code != tt.status {
				t.Fatalf("status = %d, want %d", rec.Code, tt.status)
			}
			if tt.path == "/dashboard" && tt.method == "GET" {
				if got := rec.Header().Get("Content-Type"); !strings.HasPrefix(got, "text/html") {
					t.Errorf("content type = %q", got)
				}
				if !strings.Contains(rec.Header().Get("Content-Security-Policy"), "connect-src 'self'") {
					t.Error("dashboard must restrict network connections to the same origin")
				}
				for _, marker := range []string{"<!doctype html>", "<style>", "<script>", "/v1/endpoints"} {
					if !strings.Contains(rec.Body.String(), marker) {
						t.Errorf("dashboard missing %q", marker)
					}
				}
			}
		})
	}
}
