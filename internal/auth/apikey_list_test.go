package auth

import (
	"context"
	"errors"
	"testing"
)

func TestAPIKeyStoreListUnavailableWithoutCollection(t *testing.T) {
	var store *APIKeyStore
	_, err := store.List(context.Background())
	if !errors.Is(err, ErrAPIKeyStoreUnavailable) {
		t.Fatalf("List error = %v, want %v", err, ErrAPIKeyStoreUnavailable)
	}
}
