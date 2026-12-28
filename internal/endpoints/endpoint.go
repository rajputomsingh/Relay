// Package endpoints defines webhook destinations and their lifecycle.
package endpoints

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/rajputomsingh/relay/internal/security"
	"go.mongodb.org/mongo-driver/v2/bson"
)

// ErrInvalidEndpoint indicates an endpoint failed field or URL validation.
var ErrInvalidEndpoint = errors.New("invalid endpoint")

// ValidationOptions configures endpoint URL SSRF validation.
type ValidationOptions struct {
	// AllowPrivate permits private, loopback, link-local, and internal
	// destinations. It mirrors RELAY_WEBHOOK_URL_ALLOW_PRIVATE: enabling it
	// widens the trust boundary for every tenant endpoint, not one endpoint.
	AllowPrivate bool

	// Resolver overrides DNS lookups during URL validation.
	// Defaults to net.DefaultResolver when nil.
	Resolver security.Resolver
}

// EventFilter selects which events an endpoint receives.
// An empty slice means "match all".
type EventFilter struct {
	EventTypes []string `bson:"event_types,omitempty" json:"event_types,omitempty"`
	Sources    []string `bson:"sources,omitempty"     json:"sources,omitempty"`
}

// Matches reports whether the filter accepts the given event.
// Empty filters match everything.
func (f EventFilter) Matches(source, eventType string) bool {
	if len(f.Sources) > 0 {
		found := false
		for _, s := range f.Sources {
			if s == source {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	if len(f.EventTypes) > 0 {
		found := false
		for _, t := range f.EventTypes {
			if t == eventType {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}

	return true
}

// Endpoint is a webhook destination.
type Endpoint struct {
	ID            bson.ObjectID `bson:"_id,omitempty"             json:"id"`
	TenantID      string        `bson:"tenant_id,omitempty"       json:"-"`
	Name          string        `bson:"name"                      json:"name"`
	URL           string        `bson:"url"                       json:"url"`
	SigningSecret string        `bson:"signing_secret,omitempty"  json:"-"`
	Enabled       bool          `bson:"enabled"                   json:"enabled"`
	EventFilter   EventFilter   `bson:"event_filter,omitempty"    json:"event_filter,omitempty"`
	MaxAttempts   int           `bson:"max_attempts"              json:"max_attempts"`
	RateLimitRPS  int           `bson:"rate_limit_rps,omitempty"  json:"rate_limit_rps,omitempty"`
	CreatedAt     time.Time     `bson:"created_at"                json:"created_at"`
	UpdatedAt     time.Time     `bson:"updated_at"                json:"updated_at"`
	DisabledAt    *time.Time    `bson:"disabled_at,omitempty"     json:"disabled_at,omitempty"`
}

// ValidationError describes an invalid endpoint field supplied by a caller.
type ValidationError string

func (e ValidationError) Error() string { return string(e) }

// Validate checks the endpoint's fields before persisting.
// It does not check uniqueness; that is enforced by the database.
//
// SSRF defense: literal private, loopback, link-local, unspecified, multicast,
// and reserved IP addresses, internal hostnames, and DNS resolutions that
// point to any blocked address are rejected. Delivery workers also enforce the
// same IP policy at TCP dial time via net.Dialer.Control.
func (e *Endpoint) Validate() error {
	return e.ValidateWithOptions(ValidationOptions{})
}

// ValidateWithOptions checks the endpoint's fields before persisting, applying
// opts to the destination URL SSRF policy.
func (e *Endpoint) ValidateWithOptions(opts ValidationOptions) error {
	e.Name = strings.TrimSpace(e.Name)
	e.URL = strings.TrimSpace(e.URL)
	e.SigningSecret = strings.TrimSpace(e.SigningSecret)

	switch {
	case e.Name == "":
		return ValidationError("endpoint name is required")
	case len(e.Name) > 200:
		return ValidationError("endpoint name must be at most 200 characters")
	case e.URL == "":
		return ValidationError("endpoint URL is required")
	case e.MaxAttempts < 1 || e.MaxAttempts > 20:
		return ValidationError("max_attempts must be between 1 and 20")
	case e.RateLimitRPS < 0 || e.RateLimitRPS > 1000:
		return ValidationError(
			"rate_limit_rps must be 0 (unlimited) or between 1 and 1000",
		)
	}

	if err := ValidateURLWithOptions(context.Background(), e.URL, opts); err != nil {
		return err
	}

	if e.SigningSecret != "" && len(e.SigningSecret) < 32 {
		return ValidationError(
			"signing secret must contain at least 32 characters",
		)
	}

	return nil
}

// ValidateURL verifies that rawURL is an absolute HTTP(S) URL without userinfo
// and passes SSRF destination checks using the default DNS resolver and the
// default deny-private policy.
func ValidateURL(rawURL string) error {
	return ValidateURLWithOptions(context.Background(), rawURL, ValidationOptions{})
}

// ValidateURLWithResolver verifies rawURL against SSRF rules using resolver
// for DNS lookups and the default deny-private policy.
func ValidateURLWithResolver(
	ctx context.Context,
	rawURL string,
	resolver security.Resolver,
) error {
	return ValidateURLWithOptions(ctx, rawURL, ValidationOptions{Resolver: resolver})
}

// ValidateURLWithOptions verifies that rawURL is an absolute HTTP(S) URL
// without userinfo and passes the SSRF destination policy in opts.
func ValidateURLWithOptions(
	ctx context.Context,
	rawURL string,
	opts ValidationOptions,
) error {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" {
		return errors.New("endpoint URL is required")
	}

	u, err := url.ParseRequestURI(trimmed)
	if err != nil || u.Hostname() == "" ||
		(u.Scheme != "https" && u.Scheme != "http") ||
		u.User != nil {
		return errors.New(
			"endpoint URL must be an absolute HTTP(S) URL without user information",
		)
	}

	if err := security.ValidateDestinationURL(
		ctx,
		u,
		security.DestinationOptions{
			AllowPrivate: opts.AllowPrivate,
			Resolver:     opts.Resolver,
		},
	); err != nil {
		return errors.New(
			"endpoint URL must not target a private, loopback, or link-local address",
		)
	}

	return nil
}

// ApplyEnabledState sets the endpoint's enabled state during creation.
//
// A nil pointer means the caller did not specify a state and the endpoint
// is created enabled (the default). An explicit false stamps DisabledAt
// so the disable is auditable. An explicit true clears any DisabledAt.
//
// The handler calls this after decoding the optional *bool request field.
// Store.Create also applies the enabled-by-default invariant for callers
// that construct Endpoint literals directly (tests, fixtures); see the
// comment there.
func (e *Endpoint) ApplyEnabledState(enabled *bool) {
	if enabled == nil {
		e.Enabled = true
		e.DisabledAt = nil
		return
	}
	e.Enabled = *enabled
	if e.Enabled {
		e.DisabledAt = nil
		return
	}
	now := time.Now().UTC()
	e.DisabledAt = &now
}

// Update describes a partial update to an endpoint.
// Nil fields are left unchanged.
type Update struct {
	Name          *string      `json:"name,omitempty"`
	URL           *string      `json:"url,omitempty"`
	SigningSecret *string      `json:"signing_secret,omitempty"`
	EventFilter   *EventFilter `json:"event_filter,omitempty"`
	MaxAttempts   *int         `json:"max_attempts,omitempty"`
	RateLimitRPS  *int         `json:"rate_limit_rps,omitempty"`
	Enabled       *bool        `json:"enabled,omitempty"`
}

// Apply merges the update into the endpoint and validates the result with the
// default deny-private policy.
func (u Update) Apply(e *Endpoint) error {
	return u.ApplyWithOptions(e, ValidationOptions{})
}

// ApplyWithOptions merges the update into the endpoint and validates the
// result using opts.
func (u Update) ApplyWithOptions(e *Endpoint, opts ValidationOptions) error {
	if u.Name != nil {
		e.Name = *u.Name
	}
	if u.URL != nil {
		e.URL = *u.URL
	}
	if u.SigningSecret != nil {
		e.SigningSecret = *u.SigningSecret
	}
	if u.EventFilter != nil {
		e.EventFilter = *u.EventFilter
	}
	if u.MaxAttempts != nil {
		e.MaxAttempts = *u.MaxAttempts
	}
	if u.RateLimitRPS != nil {
		e.RateLimitRPS = *u.RateLimitRPS
	}
	if u.Enabled != nil {
		e.Enabled = *u.Enabled
		if !e.Enabled && e.DisabledAt == nil {
			now := time.Now().UTC()
			e.DisabledAt = &now
		}
		if e.Enabled {
			e.DisabledAt = nil
		}
	}
	if err := e.ValidateWithOptions(opts); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidEndpoint, err)
	}
	return nil
}
