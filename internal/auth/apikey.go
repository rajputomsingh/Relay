package auth

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/rajputomsingh/relay/internal/tenant"
	"go.mongodb.org/mongo-driver/v2/bson"
	"go.mongodb.org/mongo-driver/v2/mongo"
)

const apiKeyPrefix = "relay_live_"

var (
	ErrAPIKeyStoreUnavailable = errors.New("auth: API key store unavailable")
	ErrInvalidAPIKeyRequest   = errors.New("auth: invalid API key request")
	ErrAPIKeyNotFound         = errors.New("auth: API key not found")
)

type APIKeyStore struct {
	collection *mongo.Collection
	now        func() time.Time
}

// IssuedAPIKey contains the raw secret returned once to the operator.
// Never persist or log Secret.
type IssuedAPIKey struct {
	ID        string
	Secret    string
	TenantID  tenant.TenantID
	Name      string
	CreatedAt time.Time
	ExpiresAt *time.Time
}

type apiKeyDocument struct {
	ID        bson.ObjectID `bson:"_id"`
	KeyHash   string        `bson:"key_hash"`
	TenantID  string        `bson:"tenant_id"`
	Name      string        `bson:"name"`
	CreatedAt time.Time     `bson:"created_at"`
	ExpiresAt *time.Time    `bson:"expires_at,omitempty"`
	RevokedAt *time.Time    `bson:"revoked_at,omitempty"`
}

func NewAPIKeyStore(collection *mongo.Collection) *APIKeyStore {
	return &APIKeyStore{
		collection: collection,
		now:        time.Now,
	}
}

// Issue creates a tenant-scoped API key.
// The raw secret is returned once; only its SHA-256 hash is persisted.
func (s *APIKeyStore) Issue(
	ctx context.Context,
	tenantID tenant.TenantID,
	name string,
	expiresAt *time.Time,
) (IssuedAPIKey, error) {
	if s == nil || s.collection == nil {
		return IssuedAPIKey{}, ErrAPIKeyStoreUnavailable
	}

	tenantValue := strings.TrimSpace(string(tenantID))
	name = strings.TrimSpace(name)

	if tenantValue == "" || len(tenantValue) > 128 {
		return IssuedAPIKey{}, fmt.Errorf(
			"%w: tenant ID is required and must be at most 128 bytes",
			ErrInvalidAPIKeyRequest,
		)
	}

	if name == "" || len(name) > 100 {
		return IssuedAPIKey{}, fmt.Errorf(
			"%w: name is required and must be at most 100 bytes",
			ErrInvalidAPIKeyRequest,
		)
	}

	now := s.now().UTC()

	var expiration *time.Time
	if expiresAt != nil {
		value := expiresAt.UTC()
		if !value.After(now) {
			return IssuedAPIKey{}, fmt.Errorf(
				"%w: expiration must be in the future",
				ErrInvalidAPIKeyRequest,
			)
		}
		expiration = &value
	}

	secret, err := newAPIKeySecret()
	if err != nil {
		return IssuedAPIKey{}, fmt.Errorf("generate API key: %w", err)
	}

	id := bson.NewObjectID()

	doc := apiKeyDocument{
		ID:        id,
		KeyHash:   hashAPIKey(secret),
		TenantID:  tenantValue,
		Name:      name,
		CreatedAt: now,
		ExpiresAt: expiration,
	}

	if _, err := s.collection.InsertOne(ctx, doc); err != nil {
		return IssuedAPIKey{}, fmt.Errorf("persist API key: %w", err)
	}

	return IssuedAPIKey{
		ID:        id.Hex(),
		Secret:    secret,
		TenantID:  tenant.TenantID(tenantValue),
		Name:      name,
		CreatedAt: now,
		ExpiresAt: expiration,
	}, nil
}

// Revoke revokes a key by its MongoDB document ID.
// Repeated revocation is safe and does not reset the original timestamp.
func (s *APIKeyStore) Revoke(ctx context.Context, id string) error {
	if s == nil || s.collection == nil {
		return ErrAPIKeyStoreUnavailable
	}

	objectID, err := bson.ObjectIDFromHex(strings.TrimSpace(id))
	if err != nil {
		return fmt.Errorf("%w: invalid API key ID", ErrInvalidAPIKeyRequest)
	}

	now := s.now().UTC()

	result, err := s.collection.UpdateOne(
		ctx,
		bson.M{
			"_id":        objectID,
			"revoked_at": nil,
		},
		bson.M{
			"$set": bson.M{"revoked_at": now},
		},
	)
	if err != nil {
		return fmt.Errorf("revoke API key: %w", err)
	}

	if result.MatchedCount > 0 {
		return nil
	}

	// Distinguish an already-revoked key from an unknown ID.
	var existing struct {
		RevokedAt *time.Time `bson:"revoked_at"`
	}

	err = s.collection.FindOne(
		ctx,
		bson.M{"_id": objectID},
	).Decode(&existing)

	if errors.Is(err, mongo.ErrNoDocuments) {
		return ErrAPIKeyNotFound
	}
	if err != nil {
		return fmt.Errorf("check API key revocation: %w", err)
	}

	if existing.RevokedAt != nil {
		return nil
	}

	return ErrAPIKeyNotFound
}

func newAPIKeySecret() (string, error) {
	var randomBytes [32]byte

	if _, err := rand.Read(randomBytes[:]); err != nil {
		return "", err
	}

	return apiKeyPrefix +
		base64.RawURLEncoding.EncodeToString(randomBytes[:]), nil
}

func hashAPIKey(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])
}
