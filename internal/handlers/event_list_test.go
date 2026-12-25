package handlers

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/tenant"
)

const eventListTestTenantID = "event-list-test-tenant"

func newEventListTestServer() http.Handler {
	mux := http.NewServeMux()
	NewEventsListHandler(nil).Register(mux)

	return auth.Middleware(
		auth.LegacyResolver{
			Key:    testAPIKey,
			Tenant: tenant.TenantID(eventListTestTenantID),
		},
		nil,
	)(mux)
}

func newEventListTestRequest(path, apiKey string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)

	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}

	return req
}

func TestEventListRejectsInvalidRequests(t *testing.T) {
	tests := []struct {
		name       string
		path       string
		apiKey     string
		wantStatus int
	}{
		{
			name:       "missing API key",
			path:       "/v1/events",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "incorrect API key",
			path:       "/v1/events",
			apiKey:     "incorrect-key",
			wantStatus: http.StatusUnauthorized,
		},
		{
			name:       "invalid delivery status",
			path:       "/v1/events?delivery_status=unknown",
			apiKey:     testAPIKey,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "duplicate delivery status",
			path:       "/v1/events?delivery_status=failed&delivery_status=pending",
			apiKey:     testAPIKey,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "limit too large",
			path:       "/v1/events?limit=101",
			apiKey:     testAPIKey,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "limit zero",
			path:       "/v1/events?limit=0",
			apiKey:     testAPIKey,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid limit",
			path:       "/v1/events?limit=abc",
			apiKey:     testAPIKey,
			wantStatus: http.StatusBadRequest,
		},
		{
			name:       "invalid cursor",
			path:       "/v1/events?cursor=invalid!",
			apiKey:     testAPIKey,
			wantStatus: http.StatusBadRequest,
		},
	}

	handler := newEventListTestServer()

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req := newEventListTestRequest(tt.path, tt.apiKey)

			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, req)

			if recorder.Code != tt.wantStatus {
				t.Fatalf(
					"expected status %d, got %d: %s",
					tt.wantStatus,
					recorder.Code,
					recorder.Body.String(),
				)
			}

			if !strings.Contains(recorder.Header().Get("Content-Type"), "application/json") {
				t.Errorf(
					"expected JSON content type, got %q",
					recorder.Header().Get("Content-Type"),
				)
			}
		})
	}
}

func newBareEventListTestServer() http.Handler {
	mux := http.NewServeMux()
	NewEventsListHandler(nil).Register(mux)
	return mux
}

func TestEventListRejectsMissingTenant(t *testing.T) {
	handler := newBareEventListTestServer()

	// A valid credential is present, but no trusted tenant context is supplied.
	// This test deliberately bypasses middleware to exercise the handler guard.
	req := httptest.NewRequest(http.MethodGet, "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusUnauthorized {
		t.Fatalf(
			"expected 401 for missing tenant context, got %d: %s",
			recorder.Code,
			recorder.Body.String(),
		)
	}

	if !strings.Contains(recorder.Header().Get("Content-Type"), "application/json") {
		t.Errorf(
			"expected JSON content type, got %q",
			recorder.Header().Get("Content-Type"),
		)
	}
}

func TestEventListRejectsUnsupportedMethod(t *testing.T) {
	handler := newEventListTestServer()

	req := httptest.NewRequest(http.MethodPost, "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer "+testAPIKey)

	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, req)

	if recorder.Code != http.StatusMethodNotAllowed {
		t.Fatalf(
			"expected 405, got %d: %s",
			recorder.Code,
			recorder.Body.String(),
		)
	}
}

func TestValidDeliveryStatuses(t *testing.T) {
	for _, status := range []string{"pending", "processing", "delivered", "failed", "disabled", "no_destination"} {
		if _, ok := validDeliveryStatuses[status]; !ok {
			t.Errorf("expected %q to be accepted", status)
		}
	}
}

func TestEventListAcceptsNoDestination(t *testing.T) {
	// An invalid limit stops the request before the database query. Reaching
	// limit validation confirms the status filter was accepted.
	req := newEventListTestRequest("/v1/events?delivery_status=no_destination&limit=abc", testAPIKey)
	recorder := httptest.NewRecorder()
	newEventListTestServer().ServeHTTP(recorder, req)
	if recorder.Code != http.StatusBadRequest || strings.Contains(recorder.Body.String(), "invalid delivery_status") {
		t.Fatalf("expected limit validation after accepting status, got %d: %s", recorder.Code, recorder.Body.String())
	}
	if !strings.Contains(recorder.Body.String(), "limit") {
		t.Fatalf("expected limit error, got %s", recorder.Body.String())
	}
}
