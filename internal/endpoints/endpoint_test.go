package endpoints

import (
	"context"
	"encoding/json"
	"errors"
	"net/netip"
	"testing"

	"go.mongodb.org/mongo-driver/v2/bson"
)

type stubEndpointResolver struct {
	fn func(ctx context.Context, network, host string) ([]netip.Addr, error)
}

func (s stubEndpointResolver) LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error) {
	return s.fn(ctx, network, host)
}

func TestEndpointValidate(t *testing.T) {
	valid := Endpoint{
		Name:        "billing",
		URL:         "https://example.com/hook",
		Enabled:     true,
		MaxAttempts: 8,
	}

	tests := []struct {
		name    string
		modify  func(*Endpoint)
		wantErr bool
	}{
		{
			name:   "valid endpoint",
			modify: func(*Endpoint) {},
		},
		{
			name:    "missing name",
			modify:  func(e *Endpoint) { e.Name = "" },
			wantErr: true,
		},
		{
			name:    "missing URL",
			modify:  func(e *Endpoint) { e.URL = "" },
			wantErr: true,
		},
		{
			name:    "non-absolute URL",
			modify:  func(e *Endpoint) { e.URL = "/hook" },
			wantErr: true,
		},
		{
			name:    "URL with user info",
			modify:  func(e *Endpoint) { e.URL = "https://u:p@example.com/hook" },
			wantErr: true,
		},
		{
			name:    "unsupported scheme",
			modify:  func(e *Endpoint) { e.URL = "ftp://example.com/hook" },
			wantErr: true,
		},
		{
			name:    "max attempts zero",
			modify:  func(e *Endpoint) { e.MaxAttempts = 0 },
			wantErr: true,
		},
		{
			name:    "max attempts too high",
			modify:  func(e *Endpoint) { e.MaxAttempts = 21 },
			wantErr: true,
		},
		{
			name:    "signing secret too short",
			modify:  func(e *Endpoint) { e.SigningSecret = "short" },
			wantErr: true,
		},
		{
			name: "valid signing secret",
			modify: func(e *Endpoint) {
				e.SigningSecret = "0123456789abcdef0123456789abcdef"
			},
		},
		{
			name:    "SSRF: loopback IPv4",
			modify:  func(e *Endpoint) { e.URL = "https://127.0.0.1/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: IPv6 loopback",
			modify:  func(e *Endpoint) { e.URL = "https://[::1]/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: RFC1918 10.x",
			modify:  func(e *Endpoint) { e.URL = "https://10.0.0.5/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: RFC1918 172.16.x",
			modify:  func(e *Endpoint) { e.URL = "https://172.16.0.1/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: RFC1918 192.168.x",
			modify:  func(e *Endpoint) { e.URL = "https://192.168.1.1/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: link-local (cloud metadata)",
			modify:  func(e *Endpoint) { e.URL = "https://169.254.169.254/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: IPv4-mapped IPv6 loopback",
			modify:  func(e *Endpoint) { e.URL = "https://[::ffff:127.0.0.1]/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: IPv4-mapped IPv6 metadata",
			modify:  func(e *Endpoint) { e.URL = "https://[::ffff:169.254.169.254]/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: unspecified 0.0.0.0",
			modify:  func(e *Endpoint) { e.URL = "https://0.0.0.0/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: localhost",
			modify:  func(e *Endpoint) { e.URL = "http://localhost:8080/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: metadata.google.internal",
			modify:  func(e *Endpoint) { e.URL = "http://metadata.google.internal/computeMetadata/v1/" },
			wantErr: true,
		},
		{
			name:    "SSRF: internal corp suffix",
			modify:  func(e *Endpoint) { e.URL = "https://vault.corp.internal/hook" },
			wantErr: true,
		},
		{
			name:    "SSRF: mDNS .local suffix",
			modify:  func(e *Endpoint) { e.URL = "https://db.local/hook" },
			wantErr: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := valid
			tt.modify(&cfg)
			err := cfg.Validate()
			if (err != nil) != tt.wantErr {
				t.Fatalf(
					"Validate() error = %v, wantErr %v",
					err,
					tt.wantErr,
				)
			}
		})
	}
}

func TestEventFilterMatches(t *testing.T) {
	tests := []struct {
		name      string
		filter    EventFilter
		source    string
		eventType string
		want      bool
	}{
		{
			name:      "empty filter matches everything",
			filter:    EventFilter{},
			source:    "billing",
			eventType: "invoice.paid",
			want:      true,
		},
		{
			name: "source match",
			filter: EventFilter{
				Sources: []string{"billing", "orders"},
			},
			source:    "billing",
			eventType: "invoice.paid",
			want:      true,
		},
		{
			name: "source no match",
			filter: EventFilter{
				Sources: []string{"billing"},
			},
			source:    "orders",
			eventType: "invoice.paid",
			want:      false,
		},
		{
			name: "event type match",
			filter: EventFilter{
				EventTypes: []string{"invoice.paid"},
			},
			source:    "billing",
			eventType: "invoice.paid",
			want:      true,
		},
		{
			name: "event type no match",
			filter: EventFilter{
				EventTypes: []string{"invoice.paid"},
			},
			source:    "billing",
			eventType: "invoice.failed",
			want:      false,
		},
		{
			name: "both filters match",
			filter: EventFilter{
				Sources:    []string{"billing"},
				EventTypes: []string{"invoice.paid"},
			},
			source:    "billing",
			eventType: "invoice.paid",
			want:      true,
		},
		{
			name: "source matches but type does not",
			filter: EventFilter{
				Sources:    []string{"billing"},
				EventTypes: []string{"invoice.paid"},
			},
			source:    "billing",
			eventType: "invoice.failed",
			want:      false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := tt.filter.Matches(tt.source, tt.eventType)
			if got != tt.want {
				t.Fatalf(
					"Matches(%q, %q) = %v, want %v",
					tt.source,
					tt.eventType,
					got,
					tt.want,
				)
			}
		})
	}
}
func TestEndpointTenantIDBSONSerialization(t *testing.T) {
	endpoint := Endpoint{
		TenantID: "tenant_123",
		Name:     "billing",
		URL:      "https://example.com/hook",
		Enabled:  true,
	}

	data, err := bson.Marshal(endpoint)
	if err != nil {
		t.Fatalf("bson.Marshal() error = %v", err)
	}

	var decoded bson.M
	if err := bson.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("bson.Unmarshal() error = %v", err)
	}

	got, ok := decoded["tenant_id"]
	if !ok {
		t.Fatal("tenant_id field missing from BSON")
	}

	if got != "tenant_123" {
		t.Fatalf("tenant_id = %v, want %q", got, "tenant_123")
	}
}

func TestEndpointTenantIDExcludedFromJSON(t *testing.T) {
	endpoint := Endpoint{
		TenantID: "tenant_123",
		Name:     "billing",
		URL:      "https://example.com/hook",
		Enabled:  true,
	}

	data, err := json.Marshal(endpoint)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	if string(data) == "" {
		t.Fatal("JSON output is empty")
	}

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}

	if _, ok := decoded["tenant_id"]; ok {
		t.Fatal("tenant_id must not be exposed in JSON")
	}
}

func TestValidateURLWithResolverSSRF(t *testing.T) {
	ctx := context.Background()

	t.Run("rejects hostname resolving to VPC private IP", func(t *testing.T) {
		r := stubEndpointResolver{
			fn: func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("10.0.1.50")}, nil
			},
		}
		if err := ValidateURLWithResolver(ctx, "https://internal.corp.example.com/hook", r); err == nil {
			t.Fatal("expected ValidateURLWithResolver to reject private DNS target")
		}
	})

	t.Run("rejects hostname resolving to link-local metadata IP", func(t *testing.T) {
		r := stubEndpointResolver{
			fn: func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
			},
		}
		if err := ValidateURLWithResolver(ctx, "https://evil.example.com/hook", r); err == nil {
			t.Fatal("expected ValidateURLWithResolver to reject metadata DNS target")
		}
	})

	t.Run("accepts hostname resolving strictly to public IP", func(t *testing.T) {
		r := stubEndpointResolver{
			fn: func(context.Context, string, string) ([]netip.Addr, error) {
				return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
			},
		}
		if err := ValidateURLWithResolver(ctx, "https://public.example.com/hook", r); err != nil {
			t.Fatalf("unexpected error for public DNS target: %v", err)
		}
	})
}

func TestValidateURLWithOptionsAllowPrivate(t *testing.T) {
	privateURLs := []string{
		"http://127.0.0.1:8080/hook",
		"http://localhost:8080/hook",
		"http://db.corp.internal/hook",
	}

	for _, target := range privateURLs {
		t.Run(target, func(t *testing.T) {
			if err := ValidateURLWithOptions(
				context.Background(),
				target,
				ValidationOptions{AllowPrivate: true},
			); err != nil {
				t.Fatalf("expected private destination to be allowed: %v", err)
			}

			if err := ValidateURL(target); err == nil {
				t.Fatal("default policy must reject private destination")
			}
		})
	}
}

func TestUpdateApplyWithOptionsAllowPrivate(t *testing.T) {
	ep := Endpoint{
		Name:        "billing",
		URL:         "https://example.com/hook",
		MaxAttempts: 5,
		Enabled:     true,
	}
	privateURL := "http://127.0.0.1:8080/hook"

	err := (Update{URL: &privateURL}).ApplyWithOptions(
		&ep,
		ValidationOptions{AllowPrivate: true},
	)
	if err != nil {
		t.Fatalf("expected update to allow private URL: %v", err)
	}
	if ep.URL != privateURL {
		t.Fatalf("URL = %q, want %q", ep.URL, privateURL)
	}

	err = (Update{URL: &privateURL}).Apply(&ep)
	if !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("default policy must reject private URL, got %v", err)
	}
}

func TestUpdateApplyWrapsValidationErrors(t *testing.T) {
	ep := Endpoint{
		Name:        "billing",
		URL:         "https://example.com/hook",
		MaxAttempts: 5,
		Enabled:     true,
	}
	badURL := "http://169.254.169.254/latest"
	err := (Update{URL: &badURL}).Apply(&ep)
	if !errors.Is(err, ErrInvalidEndpoint) {
		t.Fatalf("expected ErrInvalidEndpoint, got %v", err)
	}
}
