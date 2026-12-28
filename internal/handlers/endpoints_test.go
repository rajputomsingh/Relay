package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/endpoints"
	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const (
	testAPIKey   = "test-relay-api-key-that-is-at-least-32-chars"
	testTenantID = "test-tenant"
)

type fakeEndpointsStore struct {
	created   endpoints.Endpoint
	listItems []endpoints.Endpoint
	getItem   endpoints.Endpoint
	updated   endpoints.Endpoint
	disabled  endpoints.Endpoint

	// allowPrivate mirrors the configured endpoint URL policy so tests can
	// exercise stores that accept private destinations.
	allowPrivate bool

	// lastUpdate captures the most recent Update payload so tests can
	// assert on pointer fields (e.g. that Enabled arrived non-nil).
	lastUpdate     endpoints.Update
	validateUpdate bool

	err error
}

func (f *fakeEndpointsStore) Create(_ context.Context, ep endpoints.Endpoint) (endpoints.Endpoint, error) {
	if f.err != nil {
		return endpoints.Endpoint{}, f.err
	}
	// Mirror the real store: reject invalid endpoints so handler behavior
	// does not depend on which store implementation is wired in.
	if err := ep.ValidateWithOptions(endpoints.ValidationOptions{
		AllowPrivate: f.allowPrivate,
	}); err != nil {
		return endpoints.Endpoint{}, err
	}
	ep.ID = bson.NewObjectID()
	f.created = ep
	return ep, nil
}

func (f *fakeEndpointsStore) List(_ context.Context, tenantID string) ([]endpoints.Endpoint, error) {
	if f.err != nil {
		return nil, f.err
	}
	return f.listItems, nil
}

func (f *fakeEndpointsStore) Get(_ context.Context, tenantID string, id bson.ObjectID) (endpoints.Endpoint, error) {
	if f.err != nil {
		return endpoints.Endpoint{}, f.err
	}
	if f.getItem.ID != id {
		return endpoints.Endpoint{}, endpoints.ErrNotFound
	}
	return f.getItem, nil
}

func (f *fakeEndpointsStore) Update(_ context.Context, tenantID string, id bson.ObjectID, u endpoints.Update) (endpoints.Endpoint, error) {
	f.lastUpdate = u
	if f.err != nil {
		return endpoints.Endpoint{}, f.err
	}
	if f.validateUpdate {
		ep := f.getItem
		if err := u.Apply(&ep); err != nil {
			return endpoints.Endpoint{}, err
		}
		return ep, nil
	}
	ep := f.updated
	if ep.ID == bson.NilObjectID {
		ep.ID = id
	}
	return ep, nil
}

func (f *fakeEndpointsStore) Disable(_ context.Context, tenantID string, id bson.ObjectID) (endpoints.Endpoint, error) {
	if f.err != nil {
		return endpoints.Endpoint{}, f.err
	}
	ep := f.disabled
	if ep.ID == bson.NilObjectID {
		ep.ID = id
	}
	return ep, nil
}

func newEndpointsTestMux(store endpointsStore) http.Handler {
	return newEndpointsTestMuxWithOptions(store, EndpointsHandlerOptions{})
}

func newEndpointsTestMuxWithOptions(
	store endpointsStore,
	opts EndpointsHandlerOptions,
) http.Handler {
	mux := http.NewServeMux()
	NewEndpointsHandlerWithOptions(store, opts).Register(mux)
	return auth.Middleware(
		auth.LegacyResolver{Key: testAPIKey, Tenant: tenant.TenantID(testTenantID)},
		nil,
	)(mux)
}

func performEndpointRequest(
	mux http.Handler,
	method, path, body, apiKey string,
) *httptest.ResponseRecorder {
	var reader *strings.Reader
	if body != "" {
		reader = strings.NewReader(body)
	} else {
		reader = strings.NewReader("")
	}

	req := httptest.NewRequest(method, path, reader)
	if apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+apiKey)
	}
	req.Header.Set("Content-Type", "application/json")

	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestEndpointsUnauthorized(t *testing.T) {
	mux := newEndpointsTestMux(&fakeEndpointsStore{})

	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodPost, "/v1/endpoints", `{}`},
		{http.MethodGet, "/v1/endpoints", ""},
		{http.MethodGet, "/v1/endpoints/000000000000000000000000", ""},
		{http.MethodPatch, "/v1/endpoints/000000000000000000000000", `{}`},
		{http.MethodDelete, "/v1/endpoints/000000000000000000000000", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			rec := performEndpointRequest(mux, tc.method, tc.path, tc.body, "")
			if rec.Code != http.StatusUnauthorized {
				t.Fatalf("expected 401, got %d: %s", rec.Code, rec.Body.String())
			}
		})
	}
}

func TestEndpointsMethodNotAllowed(t *testing.T) {
	mux := newEndpointsTestMux(&fakeEndpointsStore{})

	rec := performEndpointRequest(
		mux, http.MethodPut, "/v1/endpoints", `{}`, testAPIKey,
	)
	if rec.Code != http.StatusMethodNotAllowed &&
		rec.Code != http.StatusNotFound {
		t.Fatalf("expected 405 or 404, got %d", rec.Code)
	}
}

func TestEndpointsCreateValidation(t *testing.T) {
	mux := newEndpointsTestMux(&fakeEndpointsStore{})

	body := `{"name":"billing","max_attempts":8}`
	rec := performEndpointRequest(mux, http.MethodPost, "/v1/endpoints", body, testAPIKey)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for missing URL, got %d: %s", rec.Code, rec.Body.String())
	}

	body = `{"name":"billing","url":"https://example.com/hook","max_attempts":8,"unexpected":true}`
	rec = performEndpointRequest(mux, http.MethodPost, "/v1/endpoints", body, testAPIKey)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for unknown field, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestEndpointsCreateSuccessDoesNotLeakSecret(t *testing.T) {
	store := &fakeEndpointsStore{}
	mux := newEndpointsTestMux(store)

	body := `{
        "name":"billing",
        "url":"https://example.com/hook",
        "signing_secret":"0123456789abcdef0123456789abcdef",
        "max_attempts":8
    }`

	rec := performEndpointRequest(mux, http.MethodPost, "/v1/endpoints", body, testAPIKey)
	if rec.Code != http.StatusCreated {
		t.Fatalf("expected 201, got %d: %s", rec.Code, rec.Body.String())
	}

	if strings.Contains(rec.Body.String(), "0123456789abcdef") {
		t.Fatal("response leaked the signing secret")
	}

	var resp endpointResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode response: %v", err)
	}
	if !resp.HasSigningSecret {
		t.Fatal("expected has_signing_secret true")
	}
	if resp.Name != "billing" {
		t.Fatalf("unexpected name: %q", resp.Name)
	}

	if store.created.TenantID != testTenantID {
		t.Fatalf("created endpoint TenantID = %q, want %q",
			store.created.TenantID, testTenantID)
	}
}

func TestEndpointsGetNotFound(t *testing.T) {
	store := &fakeEndpointsStore{
		getItem: endpoints.Endpoint{
			ID: bson.NewObjectID(),
		},
	}
	mux := newEndpointsTestMux(store)

	otherID := bson.NewObjectID()
	rec := performEndpointRequest(
		mux, http.MethodGet, "/v1/endpoints/"+otherID.Hex(), "", testAPIKey,
	)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("expected 404, got %d", rec.Code)
	}
}

func TestEndpointsListShape(t *testing.T) {
	store := &fakeEndpointsStore{
		listItems: []endpoints.Endpoint{
			{
				ID:          bson.NewObjectID(),
				Name:        "billing",
				URL:         "https://billing.example.com/hook",
				Enabled:     true,
				MaxAttempts: 8,
			},
			{
				ID:          bson.NewObjectID(),
				Name:        "orders",
				URL:         "https://orders.example.com/hook",
				Enabled:     true,
				MaxAttempts: 5,
			},
		},
	}
	mux := newEndpointsTestMux(store)

	rec := performEndpointRequest(mux, http.MethodGet, "/v1/endpoints", "", testAPIKey)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp endpointListResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &resp); err != nil {
		t.Fatalf("decode list: %v", err)
	}
	if resp.Count != 2 {
		t.Fatalf("expected count 2, got %d", resp.Count)
	}
	if len(resp.Endpoints) != 2 {
		t.Fatalf("expected 2 endpoints, got %d", len(resp.Endpoints))
	}
}

func TestEndpointsUpdate(t *testing.T) {
	id := bson.NewObjectID()
	store := &fakeEndpointsStore{
		updated: endpoints.Endpoint{
			ID:          id,
			Name:        "billing-v2",
			URL:         "https://new.example.com/hook",
			Enabled:     true,
			MaxAttempts: 5,
		},
	}
	mux := newEndpointsTestMux(store)

	body := `{"name":"billing-v2","url":"https://new.example.com/hook","max_attempts":5}`
	rec := performEndpointRequest(
		mux, http.MethodPatch, "/v1/endpoints/"+id.Hex(), body, testAPIKey,
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestEndpointsUpdateErrors(t *testing.T) {
	id := bson.NewObjectID()
	valid := endpoints.Endpoint{ID: id, Name: "billing", URL: "https://example.com/hook", MaxAttempts: 5}
	for _, tc := range []struct {
		name    string
		body    string
		store   *fakeEndpointsStore
		status  int
		message string
	}{
		{"invalid attempts", `{"max_attempts":0}`, &fakeEndpointsStore{getItem: valid, validateUpdate: true}, http.StatusBadRequest, "max_attempts must be between 1 and 20"},
		{"invalid URL", `{"url":"file:///tmp/hook"}`, &fakeEndpointsStore{getItem: valid, validateUpdate: true}, http.StatusBadRequest, "endpoint URL must be an absolute HTTP(S) URL without user information"},
		{"wrapped validation", `{"name":"new"}`, &fakeEndpointsStore{err: fmt.Errorf("update endpoint: %w", endpoints.ValidationError("endpoint name is required"))}, http.StatusBadRequest, "endpoint name is required"},
		{"storage failure", `{"name":"new"}`, &fakeEndpointsStore{err: errors.New("mongodb internal: secret URI")}, http.StatusServiceUnavailable, "endpoint update temporarily unavailable"},
		{"not found", `{"name":"new"}`, &fakeEndpointsStore{err: endpoints.ErrNotFound}, http.StatusNotFound, "endpoint not found"},
		{"name conflict", `{"name":"new"}`, &fakeEndpointsStore{err: endpoints.ErrNameConflict}, http.StatusConflict, "endpoint name already exists"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := performEndpointRequest(newEndpointsTestMux(tc.store), http.MethodPatch, "/v1/endpoints/"+id.Hex(), tc.body, testAPIKey)
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d: %s", rec.Code, tc.status, rec.Body.String())
			}
			var response struct {
				Error string `json:"error"`
			}
			if err := json.Unmarshal(rec.Body.Bytes(), &response); err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(response.Error, tc.message) || strings.Contains(response.Error, "secret URI") {
				t.Fatalf("unexpected error response %q", response.Error)
			}
		})
	}
}

func TestEndpointsUpdateEnabled(t *testing.T) {
	id := bson.NewObjectID()

	for _, tc := range []struct {
		name    string
		body    string
		wantPtr bool // whether req.Enabled should be non-nil
		want    bool // value when wantPtr
	}{
		{
			name:    "enabled false disables",
			body:    `{"enabled":false}`,
			wantPtr: true,
			want:    false,
		},
		{
			name:    "enabled true re-enables",
			body:    `{"enabled":true}`,
			wantPtr: true,
			want:    true,
		},
		{
			name:    "enabled omitted leaves unchanged",
			body:    `{"name":"renamed"}`,
			wantPtr: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &fakeEndpointsStore{
				updated: endpoints.Endpoint{
					ID:          id,
					Name:        "billing",
					URL:         "https://example.com/hook",
					Enabled:     true,
					MaxAttempts: 5,
				},
			}
			mux := newEndpointsTestMux(store)

			rec := performEndpointRequest(
				mux, http.MethodPatch, "/v1/endpoints/"+id.Hex(), tc.body, testAPIKey,
			)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
			}
			if tc.wantPtr {
				if store.lastUpdate.Enabled == nil {
					t.Fatal("req.Enabled = nil; want non-nil")
				}
				if *store.lastUpdate.Enabled != tc.want {
					t.Fatalf("*req.Enabled = %v; want %v", *store.lastUpdate.Enabled, tc.want)
				}
			} else if store.lastUpdate.Enabled != nil {
				t.Fatalf("req.Enabled = %v; want nil", *store.lastUpdate.Enabled)
			}
		})
	}
}

func TestEndpointsDelete(t *testing.T) {
	id := bson.NewObjectID()
	store := &fakeEndpointsStore{
		disabled: endpoints.Endpoint{
			ID:      id,
			Name:    "billing",
			URL:     "https://example.com/hook",
			Enabled: false,
		},
	}
	mux := newEndpointsTestMux(store)

	rec := performEndpointRequest(
		mux, http.MethodDelete, "/v1/endpoints/"+id.Hex(), "", testAPIKey,
	)
	if rec.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d: %s", rec.Code, rec.Body.String())
	}

	var resp map[string]any
	if err := json.NewDecoder(bytes.NewReader(rec.Body.Bytes())).Decode(&resp); err != nil {
		t.Fatalf("decode delete response: %v", err)
	}
	if resp["status"] != "disabled" {
		t.Fatalf("expected status disabled, got %v", resp["status"])
	}
}

func TestEndpointsCreateConflict(t *testing.T) {
	store := &fakeEndpointsStore{err: endpoints.ErrNameConflict}
	mux := newEndpointsTestMux(store)

	body := `{"name":"billing","url":"https://example.com/hook","max_attempts":8}`
	rec := performEndpointRequest(mux, http.MethodPost, "/v1/endpoints", body, testAPIKey)
	if rec.Code != http.StatusConflict {
		t.Fatalf("expected 409, got %d: %s", rec.Code, rec.Body.String())
	}
}

func TestEndpointsStoreFailureDoesNotLeak(t *testing.T) {
	store := &fakeEndpointsStore{err: errors.New("mongodb internal: secret URI")}
	mux := newEndpointsTestMux(store)

	rec := performEndpointRequest(mux, http.MethodGet, "/v1/endpoints", "", testAPIKey)
	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d", rec.Code)
	}
	if strings.Contains(rec.Body.String(), "mongodb internal") {
		t.Fatal("response leaked internal error details")
	}
}

func TestEndpointsRejectsSSRFOnCreateAndUpdate(t *testing.T) {
	id := bson.NewObjectID()
	mux := newEndpointsTestMux(&fakeEndpointsStore{
		updated: endpoints.Endpoint{
			ID:          id,
			Name:        "billing",
			URL:         "https://example.com/hook",
			Enabled:     true,
			MaxAttempts: 8,
		},
	})

	ssrfURLs := []string{
		"http://169.254.169.254/latest/meta-data",
		"http://127.0.0.1:8080/hook",
		"http://[::ffff:127.0.0.1]/hook",
		"http://localhost:8080/hook",
		"http://metadata.google.internal/computeMetadata/v1/",
		"https://db.corp.internal/hook",
	}

	for _, target := range ssrfURLs {
		t.Run("create "+target, func(t *testing.T) {
			body := `{"name":"ssrf","url":"` + target + `","max_attempts":8}`
			rec := performEndpointRequest(mux, http.MethodPost, "/v1/endpoints", body, testAPIKey)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("POST %s returned %d, want 400: %s", target, rec.Code, rec.Body.String())
			}
		})

		t.Run("update "+target, func(t *testing.T) {
			body := `{"url":"` + target + `"}`
			rec := performEndpointRequest(mux, http.MethodPatch, "/v1/endpoints/"+id.Hex(), body, testAPIKey)
			if rec.Code != http.StatusBadRequest {
				t.Fatalf("PATCH %s returned %d, want 400: %s", target, rec.Code, rec.Body.String())
			}
		})
	}
}

func TestEndpointsAllowPrivateConfiguration(t *testing.T) {
	privateURLs := []string{
		"http://127.0.0.1:8080/hook",
		"http://localhost:8080/hook",
		"http://db.corp.internal/hook",
	}

	for _, allow := range []bool{false, true} {
		name := "denied"
		if allow {
			name = "allowed"
		}

		t.Run(name, func(t *testing.T) {
			id := bson.NewObjectID()
			store := &fakeEndpointsStore{
				allowPrivate: allow,
				updated: endpoints.Endpoint{
					ID:          id,
					Name:        "billing",
					URL:         "https://example.com/hook",
					Enabled:     true,
					MaxAttempts: 8,
				},
			}
			mux := newEndpointsTestMuxWithOptions(store, EndpointsHandlerOptions{
				AllowPrivateWebhookURLs: allow,
			})

			for _, target := range privateURLs {
				t.Run("create "+target, func(t *testing.T) {
					body := `{"name":"private","url":"` + target + `","max_attempts":8}`
					rec := performEndpointRequest(
						mux, http.MethodPost, "/v1/endpoints", body, testAPIKey,
					)

					want := http.StatusBadRequest
					if allow {
						want = http.StatusCreated
					}
					if rec.Code != want {
						t.Fatalf("POST %s returned %d, want %d: %s",
							target, rec.Code, want, rec.Body.String())
					}
				})

				t.Run("update "+target, func(t *testing.T) {
					body := `{"url":"` + target + `"}`
					rec := performEndpointRequest(
						mux,
						http.MethodPatch,
						"/v1/endpoints/"+id.Hex(),
						body,
						testAPIKey,
					)

					want := http.StatusBadRequest
					if allow {
						want = http.StatusOK
					}
					if rec.Code != want {
						t.Fatalf("PATCH %s returned %d, want %d: %s",
							target, rec.Code, want, rec.Body.String())
					}
				})
			}
		})
	}
}

func TestEndpointsUpdateMapsValidationErrorToBadRequest(t *testing.T) {
	id := bson.NewObjectID()
	mux := newEndpointsTestMux(&fakeEndpointsStore{
		err: errors.Join(endpoints.ErrInvalidEndpoint, errors.New("max_attempts must be between 1 and 20")),
	})

	rec := performEndpointRequest(
		mux,
		http.MethodPatch,
		"/v1/endpoints/"+id.Hex(),
		`{"max_attempts":999}`,
		testAPIKey,
	)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 for ErrInvalidEndpoint, got %d: %s", rec.Code, rec.Body.String())
	}
}
