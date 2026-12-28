package handlers

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"time"

	"github.com/rajputomsingh/relay/internal/endpoints"
	"github.com/rajputomsingh/relay/internal/security"
	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
)

const endpointsTimeout = 5 * time.Second

type endpointsStore interface {
	Create(context.Context, endpoints.Endpoint) (endpoints.Endpoint, error)
	List(context.Context, string) ([]endpoints.Endpoint, error)
	Get(context.Context, string, bson.ObjectID) (endpoints.Endpoint, error)
	Update(context.Context, string, bson.ObjectID, endpoints.Update) (endpoints.Endpoint, error)
	Disable(context.Context, string, bson.ObjectID) (endpoints.Endpoint, error)
}

// EndpointsHandlerOptions configures endpoint request validation.
type EndpointsHandlerOptions struct {
	// AllowPrivateWebhookURLs permits private, loopback, link-local, and
	// internal endpoint URLs. It mirrors RELAY_WEBHOOK_URL_ALLOW_PRIVATE and
	// applies to every tenant endpoint.
	AllowPrivateWebhookURLs bool

	// Resolver overrides DNS lookups during URL validation.
	// Defaults to net.DefaultResolver when nil.
	Resolver security.Resolver
}

// EndpointsHandler exposes tenant-scoped endpoint CRUD over HTTP.
// Authentication and tenant resolution are handled by auth.Middleware.
type EndpointsHandler struct {
	store   endpointsStore
	options EndpointsHandlerOptions
}

// NewEndpointsHandler creates an EndpointsHandler with the default
// deny-private SSRF policy.
func NewEndpointsHandler(store endpointsStore) *EndpointsHandler {
	return NewEndpointsHandlerWithOptions(store, EndpointsHandlerOptions{})
}

// NewEndpointsHandlerWithOptions creates an EndpointsHandler that validates
// endpoint URLs with opts.
func NewEndpointsHandlerWithOptions(
	store endpointsStore,
	opts EndpointsHandlerOptions,
) *EndpointsHandler {
	return &EndpointsHandler{store: store, options: opts}
}

func (h *EndpointsHandler) validationOptions() endpoints.ValidationOptions {
	return endpoints.ValidationOptions{
		AllowPrivate: h.options.AllowPrivateWebhookURLs,
		Resolver:     h.options.Resolver,
	}
}

// Register wires the handler into the mux.
func (h *EndpointsHandler) Register(mux *http.ServeMux) {
	mux.HandleFunc("POST /v1/endpoints", h.create)
	mux.HandleFunc("GET /v1/endpoints", h.list)
	mux.HandleFunc("GET /v1/endpoints/{id}", h.get)
	mux.HandleFunc("PATCH /v1/endpoints/{id}", h.update)
	mux.HandleFunc("DELETE /v1/endpoints/{id}", h.delete)
}

// endpointResponse is the safe projection returned to clients.
// It never contains the signing secret.
type endpointResponse struct {
	ID               string                 `json:"id"`
	Name             string                 `json:"name"`
	URL              string                 `json:"url"`
	Enabled          bool                   `json:"enabled"`
	MaxAttempts      int                    `json:"max_attempts"`
	RateLimitRPS     int                    `json:"rate_limit_rps,omitempty"`
	HasSigningSecret bool                   `json:"has_signing_secret"`
	EventFilter      *endpoints.EventFilter `json:"event_filter,omitempty"`
	CreatedAt        time.Time              `json:"created_at"`
	UpdatedAt        time.Time              `json:"updated_at"`
	DisabledAt       *time.Time             `json:"disabled_at,omitempty"`
}

type endpointListResponse struct {
	Count     int                `json:"count"`
	Endpoints []endpointResponse `json:"endpoints"`
}

type createEndpointRequest struct {
	Name          string                 `json:"name"`
	URL           string                 `json:"url"`
	SigningSecret string                 `json:"signing_secret"`
	MaxAttempts   int                    `json:"max_attempts"`
	RateLimitRPS  int                    `json:"rate_limit_rps"`
	EventFilter   *endpoints.EventFilter `json:"event_filter"`
	// Enabled is optional. When omitted, the endpoint is created enabled.
	// When explicitly false, it is created disabled.
	Enabled *bool `json:"enabled"`
}

type updateEndpointRequest struct {
	Name          *string                `json:"name"`
	URL           *string                `json:"url"`
	SigningSecret *string                `json:"signing_secret"`
	Enabled       *bool                  `json:"enabled"`
	MaxAttempts   *int                   `json:"max_attempts"`
	RateLimitRPS  *int                   `json:"rate_limit_rps"`
	EventFilter   *endpoints.EventFilter `json:"event_filter"`
}

func (h *EndpointsHandler) create(w http.ResponseWriter, r *http.Request) {
	tid := tenant.MustFromContext(r.Context())

	var req createEndpointRequest
	if !decodeBody(w, r, &req) {
		return
	}

	var filter endpoints.EventFilter
	if req.EventFilter != nil {
		filter = *req.EventFilter
	}
	ep := endpoints.Endpoint{
		TenantID:      string(tid),
		Name:          req.Name,
		URL:           req.URL,
		SigningSecret: req.SigningSecret,
		MaxAttempts:   req.MaxAttempts,
		RateLimitRPS:  req.RateLimitRPS,
		EventFilter:   filter,
	}
	// Resolve the optional *bool into a concrete enabled state, stamping
	// DisabledAt on an explicit disable for auditing. The store also
	// applies the enabled-by-default invariant for literal-constructed
	// endpoints; see Store.Create.
	ep.ApplyEnabledState(req.Enabled)

	// Validate at the handler so client errors are rejected before any
	// store round-trip and so the HTTP status does not depend on which
	// store implementation is wired in.
	if err := ep.ValidateWithOptions(h.validationOptions()); err != nil {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid endpoint: " + err.Error(),
		})
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), endpointsTimeout)
	defer cancel()

	created, err := h.store.Create(ctx, ep)
	if err != nil {
		writeEndpointStoreError(w, err, "create")
		return
	}

	writeEventJSON(w, http.StatusCreated, toEndpointResponse(created))
}

func (h *EndpointsHandler) list(w http.ResponseWriter, r *http.Request) {
	tid := tenant.MustFromContext(r.Context())

	ctx, cancel := context.WithTimeout(r.Context(), endpointsTimeout)
	defer cancel()

	eps, err := h.store.List(ctx, string(tid))
	if err != nil {
		writeEndpointStoreError(w, err, "list")
		return
	}

	resp := endpointListResponse{
		Count:     len(eps),
		Endpoints: make([]endpointResponse, 0, len(eps)),
	}
	for _, ep := range eps {
		resp.Endpoints = append(resp.Endpoints, toEndpointResponse(ep))
	}

	writeEventJSON(w, http.StatusOK, resp)
}

func (h *EndpointsHandler) get(w http.ResponseWriter, r *http.Request) {
	tid := tenant.MustFromContext(r.Context())

	id, ok := parseEndpointID(w, r)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), endpointsTimeout)
	defer cancel()

	ep, err := h.store.Get(ctx, string(tid), id)
	if err != nil {
		writeEndpointStoreError(w, err, "get")
		return
	}

	writeEventJSON(w, http.StatusOK, toEndpointResponse(ep))
}

func (h *EndpointsHandler) update(w http.ResponseWriter, r *http.Request) {
	tid := tenant.MustFromContext(r.Context())

	id, ok := parseEndpointID(w, r)
	if !ok {
		return
	}

	var req updateEndpointRequest
	if !decodeBody(w, r, &req) {
		return
	}

	if req.URL != nil {
		if err := endpoints.ValidateURLWithOptions(
			r.Context(), *req.URL, h.validationOptions(),
		); err != nil {
			writeEventJSON(w, http.StatusBadRequest, map[string]any{
				"error": "invalid endpoint: " + err.Error(),
			})
			return
		}
	}

	ctx, cancel := context.WithTimeout(r.Context(), endpointsTimeout)
	defer cancel()
	updated, err := h.store.Update(ctx, string(tid), id, endpoints.Update{
		Name:          req.Name,
		URL:           req.URL,
		SigningSecret: req.SigningSecret,
		Enabled:       req.Enabled,
		MaxAttempts:   req.MaxAttempts,
		RateLimitRPS:  req.RateLimitRPS,
		EventFilter:   req.EventFilter,
	})
	if err != nil {
		writeEndpointStoreError(w, err, "update")
		return
	}

	writeEventJSON(w, http.StatusOK, toEndpointResponse(updated))
}

func (h *EndpointsHandler) delete(w http.ResponseWriter, r *http.Request) {
	tid := tenant.MustFromContext(r.Context())

	id, ok := parseEndpointID(w, r)
	if !ok {
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), endpointsTimeout)
	defer cancel()

	if _, err := h.store.Disable(ctx, string(tid), id); err != nil {
		writeEndpointStoreError(w, err, "disable")
		return
	}

	writeEventJSON(w, http.StatusOK, map[string]any{
		"status": "disabled",
	})
}

func parseEndpointID(w http.ResponseWriter, r *http.Request) (bson.ObjectID, bool) {
	id, err := bson.ObjectIDFromHex(r.PathValue("id"))
	if err != nil {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid endpoint id",
		})
		return bson.NilObjectID, false
	}
	return id, true
}

func decodeBody(w http.ResponseWriter, r *http.Request, dst any) bool {
	body, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "failed to read request body",
		})
		return false
	}

	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		// Log safe request metadata only. Never log the request body:
		// create requests can contain signing_secret.
		slog.Warn("rejected request body",
			"error", err,
			"method", r.Method,
			"path", r.URL.Path,
			"content_type", r.Header.Get("Content-Type"),
			"body_bytes", len(body),
		)
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid request body",
		})
		return false
	}
	return true
}

func toEndpointResponse(ep endpoints.Endpoint) endpointResponse {
	return endpointResponse{
		ID:               ep.ID.Hex(),
		Name:             ep.Name,
		URL:              ep.URL,
		Enabled:          ep.Enabled,
		MaxAttempts:      ep.MaxAttempts,
		RateLimitRPS:     ep.RateLimitRPS,
		HasSigningSecret: ep.SigningSecret != "",
		EventFilter:      eventFilterPtr(ep.EventFilter),
		CreatedAt:        ep.CreatedAt,
		UpdatedAt:        ep.UpdatedAt,
		DisabledAt:       ep.DisabledAt,
	}
}

// eventFilterPtr returns nil when the filter is empty, otherwise a pointer
// to a copy. This preserves the "omitempty" JSON behavior: an endpoint with
// no filter should serialize without an event_filter field.
func eventFilterPtr(f endpoints.EventFilter) *endpoints.EventFilter {
	if len(f.Sources) == 0 && len(f.EventTypes) == 0 {
		return nil
	}
	return &f
}

func writeEndpointStoreError(w http.ResponseWriter, err error, op string) {
	var validationErr endpoints.ValidationError
	switch {
	case errors.As(err, &validationErr):
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": "invalid endpoint: " + validationErr.Error(),
		})
	case errors.Is(err, endpoints.ErrInvalidEndpoint):
		writeEventJSON(w, http.StatusBadRequest, map[string]any{
			"error": err.Error(),
		})
	case errors.Is(err, endpoints.ErrNotFound):
		writeEventJSON(w, http.StatusNotFound, map[string]any{
			"error": "endpoint not found",
		})
	case errors.Is(err, endpoints.ErrNameConflict):
		writeEventJSON(w, http.StatusConflict, map[string]any{
			"error": "endpoint name already exists",
		})
	case errors.Is(err, endpoints.ErrMissingTenant):
		writeEventJSON(w, http.StatusInternalServerError, map[string]any{
			"error": "internal error",
		})
	default:
		writeEventJSON(w, http.StatusServiceUnavailable, map[string]any{
			"error": "endpoint " + op + " temporarily unavailable",
		})
	}
}
