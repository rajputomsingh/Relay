package auth_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/tenant"
)

type resolverFunc func(
	context.Context,
	string,
) (tenant.TenantID, error)

func (f resolverFunc) Resolve(
	ctx context.Context,
	key string,
) (tenant.TenantID, error) {
	return f(ctx, key)
}

func TestMiddleware_MissingAuth(t *testing.T) {
	mw := auth.Middleware(auth.LegacyResolver{Key: "k", Tenant: "t"}, nil)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler must not be reached")
	}))
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest("GET", "/v1/events", nil))
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestMiddleware_InvalidKey(t *testing.T) {
	mw := auth.Middleware(auth.LegacyResolver{Key: "k", Tenant: "t"}, nil)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Fatal("handler must not be reached")
	}))
	req := httptest.NewRequest("GET", "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer wrong")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("got %d", rec.Code)
	}
}

func TestMiddleware_PublicPassthrough(t *testing.T) {
	mw := auth.Middleware(auth.LegacyResolver{Key: "k", Tenant: "t"}, []string{"/v1/health"})
	called := false
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
		if _, ok := tenant.FromContext(r.Context()); ok {
			t.Error("public route must not have tenant")
		}
	}))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/health", nil))
	if !called {
		t.Fatal("handler not called")
	}
}

func TestMiddleware_PublicPrefixPassthrough(t *testing.T) {
	mw := auth.Middleware(auth.LegacyResolver{Key: "k", Tenant: "t"}, []string{"/swagger/"})
	called := false
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		called = true
	}))
	for _, p := range []string{"/swagger/", "/swagger/index.html", "/swagger/doc.json"} {
		called = false
		h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", p, nil))
		if !called {
			t.Errorf("path %s not passed through", p)
		}
	}
	called = false
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/v1/events", nil))
	if called {
		t.Error("protected route passed through")
	}
}

func TestMiddleware_InjectsTenant(t *testing.T) {
	mw := auth.Middleware(auth.LegacyResolver{Key: "k", Tenant: "tenant-a"}, nil)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tid := tenant.MustFromContext(r.Context()); tid != "tenant-a" {
			t.Errorf("got %q", tid)
		}
	}))
	req := httptest.NewRequest("GET", "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer k")
	h.ServeHTTP(httptest.NewRecorder(), req)
}

func TestMiddleware_SpoofingIgnored(t *testing.T) {
	mw := auth.Middleware(auth.LegacyResolver{Key: "k", Tenant: "tenant-a"}, nil)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tid := tenant.MustFromContext(r.Context()); tid != "tenant-a" {
			t.Errorf("spoof leaked: %q", tid)
		}
	}))
	req := httptest.NewRequest("GET", "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer k")
	req.Header.Set("X-Tenant-ID", "tenant-evil")
	req.Header.Set("X-Tenant", "tenant-evil")
	h.ServeHTTP(httptest.NewRecorder(), req)
}

func TestMiddleware_ConcurrentNoLeak(t *testing.T) {
	mw := auth.Middleware(auth.LegacyResolver{Key: "k", Tenant: "tenant-a"}, nil)
	h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if tid := tenant.MustFromContext(r.Context()); tid != "tenant-a" {
			t.Errorf("leak: %q", tid)
		}
	}))
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			req := httptest.NewRequest("GET", "/v1/events", nil)
			req.Header.Set("Authorization", "Bearer k")
			h.ServeHTTP(httptest.NewRecorder(), req)
		}()
	}
	wg.Wait()
}

func TestMiddleware_ResolverUnavailable(t *testing.T) {
	resolver := resolverFunc(
		func(
			_ context.Context,
			_ string,
		) (tenant.TenantID, error) {
			return "", auth.ErrAPIKeyStoreUnavailable
		},
	)

	mw := auth.Middleware(resolver, nil)

	h := mw(http.HandlerFunc(func(
		w http.ResponseWriter,
		r *http.Request,
	) {
		t.Fatal("handler must not be reached")
	}))

	req := httptest.NewRequest("GET", "/v1/events", nil)
	req.Header.Set("Authorization", "Bearer valid-looking-key")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusServiceUnavailable {
		t.Fatalf(
			"want status %d, got %d",
			http.StatusServiceUnavailable,
			rec.Code,
		)
	}
}

func TestMiddleware_AuthenticationErrorsAreJSON(t *testing.T) {
	tests := []struct {
		name       string
		header     string
		wantStatus int
		wantBody   string
	}{
		{
			name:       "missing credentials",
			wantStatus: http.StatusUnauthorized,
			wantBody:   `{"error":"unauthorized"}`,
		},
		{
			name:       "invalid credentials",
			header:     "Bearer wrong",
			wantStatus: http.StatusUnauthorized,
			wantBody:   `{"error":"unauthorized"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			mw := auth.Middleware(
				auth.LegacyResolver{Key: "correct-key", Tenant: "tenant-a"},
				nil,
			)

			h := mw(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				t.Fatal("handler must not be reached")
			}))

			req := httptest.NewRequest("GET", "/v1/events", nil)
			if tt.header != "" {
				req.Header.Set("Authorization", tt.header)
			}

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			if rec.Code != tt.wantStatus {
				t.Fatalf("status = %d, want %d", rec.Code, tt.wantStatus)
			}

			if got := rec.Header().Get("Content-Type"); got != "application/json" {
				t.Errorf("Content-Type = %q, want application/json", got)
			}

			if !strings.Contains(rec.Body.String(), tt.wantBody) {
				t.Errorf("body = %q, want to contain %q", rec.Body.String(), tt.wantBody)
			}
		})
	}
}
