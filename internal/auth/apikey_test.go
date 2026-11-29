package auth

import (
	"encoding/base64"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestNewAPIKeySecret(t *testing.T) {
	first, err := newAPIKeySecret()
	if err != nil {
		t.Fatalf("generate first key: %v", err)
	}

	second, err := newAPIKeySecret()
	if err != nil {
		t.Fatalf("generate second key: %v", err)
	}

	if first == second {
		t.Fatal("generated API keys must be unique")
	}

	if !strings.HasPrefix(first, apiKeyPrefix) {
		t.Fatalf("key must start with %q", apiKeyPrefix)
	}

	encoded := strings.TrimPrefix(first, apiKeyPrefix)
	decoded, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("decode generated key: %v", err)
	}

	if len(decoded) != 32 {
		t.Fatalf("expected 32 random bytes, got %d", len(decoded))
	}
}

func TestHashAPIKey(t *testing.T) {
	first := hashAPIKey("relay_live_test-secret")
	second := hashAPIKey("relay_live_test-secret")

	if first != second {
		t.Fatal("hash must be deterministic")
	}

	if first == "relay_live_test-secret" {
		t.Fatal("raw API key must not be stored as its hash")
	}

	decoded, err := hex.DecodeString(first)
	if err != nil {
		t.Fatalf("hash must be hexadecimal: %v", err)
	}

	if len(decoded) != 32 {
		t.Fatalf("expected SHA-256 hash, got %d bytes", len(decoded))
	}
}

func TestTenantFromAPIKeyDocument(t *testing.T) {
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.UTC)

	future := now.Add(time.Hour)
	expired := now.Add(-time.Hour)
	exactExpiry := now
	revokedAt := now.Add(-time.Minute)

	tests := []struct {
		name    string
		doc     apiKeyDocument
		wantErr error
	}{
		{
			name: "valid key without expiration",
			doc: apiKeyDocument{
				TenantID: "tenant-a",
			},
		},
		{
			name: "valid key with future expiration",
			doc: apiKeyDocument{
				TenantID:  "tenant-a",
				ExpiresAt: &future,
			},
		},
		{
			name: "expired key",
			doc: apiKeyDocument{
				TenantID:  "tenant-a",
				ExpiresAt: &expired,
			},
			wantErr: ErrExpiredKey,
		},
		{
			name: "expiration at current time",
			doc: apiKeyDocument{
				TenantID:  "tenant-a",
				ExpiresAt: &exactExpiry,
			},
			wantErr: ErrExpiredKey,
		},
		{
			name: "revoked key",
			doc: apiKeyDocument{
				TenantID:  "tenant-a",
				RevokedAt: &revokedAt,
			},
			wantErr: ErrRevokedKey,
		},
		{
			name: "revoked key takes precedence over expiration",
			doc: apiKeyDocument{
				TenantID:  "tenant-a",
				ExpiresAt: &expired,
				RevokedAt: &revokedAt,
			},
			wantErr: ErrRevokedKey,
		},
		{
			name: "missing tenant",
			doc: apiKeyDocument{
				TenantID: "",
			},
			wantErr: ErrUnresolvedTen,
		},
		{
			name: "whitespace tenant",
			doc: apiKeyDocument{
				TenantID: " \t ",
			},
			wantErr: ErrUnresolvedTen,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := tenantFromAPIKeyDocument(tt.doc, now)

			if !errors.Is(err, tt.wantErr) {
				t.Fatalf("error = %v, want %v", err, tt.wantErr)
			}

			if tt.wantErr == nil && got != "tenant-a" {
				t.Fatalf("tenant = %q, want tenant-a", got)
			}
		})
	}
}
