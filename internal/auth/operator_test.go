package auth_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rajputomsingh/relay/internal/auth"
)

const testOperatorKey = "operator-secret-key-with-at-least-32-characters"

func TestOperatorMiddleware(t *testing.T) {
	tests := []struct {
		name           string
		configuredKey  string
		authorization  string
		expectedStatus int
		handlerCalled  bool
	}{
		{
			name:           "valid operator key",
			configuredKey:  testOperatorKey,
			authorization:  "Bearer " + testOperatorKey,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
		{
			name:           "missing authorization header",
			configuredKey:  testOperatorKey,
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "invalid operator key",
			configuredKey:  testOperatorKey,
			authorization:  "Bearer incorrect-operator-key",
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "tenant key rejected",
			configuredKey:  testOperatorKey,
			authorization:  "Bearer tenant-api-key",
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "empty configured operator key",
			authorization:  "Bearer " + testOperatorKey,
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "empty bearer token",
			configuredKey:  testOperatorKey,
			authorization:  "Bearer ",
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "wrong authorization scheme",
			configuredKey:  testOperatorKey,
			authorization:  "Basic " + testOperatorKey,
			expectedStatus: http.StatusUnauthorized,
		},
		{
			name:           "lowercase bearer scheme",
			configuredKey:  testOperatorKey,
			authorization:  "bearer " + testOperatorKey,
			expectedStatus: http.StatusOK,
			handlerCalled:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			handlerCalled := false

			next := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				handlerCalled = true
				w.WriteHeader(http.StatusOK)
			})

			protected := auth.OperatorMiddleware(tt.configuredKey)(next)

			req := httptest.NewRequest(http.MethodGet, "/metrics", nil)
			if tt.authorization != "" {
				req.Header.Set("Authorization", tt.authorization)
			}

			recorder := httptest.NewRecorder()
			protected.ServeHTTP(recorder, req)

			if recorder.Code != tt.expectedStatus {
				t.Errorf(
					"expected status %d, got %d",
					tt.expectedStatus,
					recorder.Code,
				)
			}

			if handlerCalled != tt.handlerCalled {
				t.Errorf(
					"expected handlerCalled=%v, got %v",
					tt.handlerCalled,
					handlerCalled,
				)
			}

			if tt.expectedStatus == http.StatusUnauthorized {
				contentType := recorder.Header().Get("Content-Type")
				if !strings.Contains(contentType, "application/json") {
					t.Errorf("expected JSON Content-Type, got %q", contentType)
				}

				if !strings.Contains(recorder.Body.String(), `"error":"unauthorized"`) {
					t.Errorf("unexpected unauthorized response: %q", recorder.Body.String())
				}
			}
		})
	}
}
