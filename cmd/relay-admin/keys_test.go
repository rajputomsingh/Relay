package main

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/tenant"
)

type fakeAPIKeyStore struct {
	issued      auth.IssuedAPIKey
	issueTenant tenant.TenantID
	issueName   string
	issueExpiry *time.Time
	issueErr    error
	listed      []auth.APIKeyMetadata
	listErr     error
	revokedID   string
	revokeErr   error
}

func (f *fakeAPIKeyStore) Issue(
	_ context.Context,
	tenantID tenant.TenantID,
	name string,
	expiresAt *time.Time,
) (auth.IssuedAPIKey, error) {
	f.issueTenant = tenantID
	f.issueName = name
	f.issueExpiry = expiresAt

	return f.issued, f.issueErr
}

func (f *fakeAPIKeyStore) List(
	context.Context,
) ([]auth.APIKeyMetadata, error) {
	return f.listed, f.listErr
}

func (f *fakeAPIKeyStore) Revoke(
	_ context.Context,
	id string,
) error {
	f.revokedID = id
	return f.revokeErr
}

func fakeFactory(
	store apiKeyStore,
	factoryErr error,
) apiKeyStoreFactory {
	return func(context.Context) (apiKeyStore, func() error, error) {
		return store, func() error { return nil }, factoryErr
	}
}

func executeCommandWithFactory(
	factory apiKeyStoreFactory,
	now func() time.Time,
	args ...string,
) (string, error) {
	root := newRootCommand(factory, now)

	var output bytes.Buffer

	root.SetOut(&output)
	root.SetErr(&output)
	root.SetArgs(args)

	err := root.Execute()

	return output.String(), err
}

func TestCreateKeyCommand(t *testing.T) {
	now := time.Date(
		2026, 11, 30, 12, 0, 0, 0, time.UTC,
	)
	future := now.Add(2 * time.Hour)

	store := &fakeAPIKeyStore{
		issued: auth.IssuedAPIKey{
			ID:        "65b000000000000000000001",
			Secret:    "relay_live_one-time-secret",
			TenantID:  "tenant-acme",
			Name:      "Production",
			ExpiresAt: &future,
		},
	}

	out, err := executeCommandWithFactory(
		fakeFactory(store, nil),
		func() time.Time { return now },
		"keys", "create",
		"--tenant", "tenant-acme",
		"--name", "Production",
		"--expires-at", future.Format(time.RFC3339),
	)

	if err != nil {
		t.Fatalf("execute create: %v", err)
	}

	if store.issueTenant != "tenant-acme" ||
		store.issueName != "Production" {
		t.Fatalf(
			"unexpected issue arguments: tenant=%q name=%q",
			store.issueTenant,
			store.issueName,
		)
	}

	if store.issueExpiry == nil ||
		!store.issueExpiry.Equal(future) {
		t.Fatalf(
			"expiration = %v, want %v",
			store.issueExpiry,
			future,
		)
	}

	if strings.Count(out, store.issued.Secret) != 1 {
		t.Fatalf(
			"secret must be printed exactly once, output: %q",
			out,
		)
	}

	if !strings.Contains(out, "Copy this secret now") {
		t.Fatalf(
			"missing one-time-secret warning: %q",
			out,
		)
	}
}

func TestCreateKeyRejectsInvalidExpirationBeforeConnecting(
	t *testing.T,
) {
	called := false

	factory := func(
		context.Context,
	) (apiKeyStore, func() error, error) {
		called = true
		return &fakeAPIKeyStore{}, func() error { return nil }, nil
	}

	now := time.Date(
		2026, 11, 30, 12, 0, 0, 0, time.UTC,
	)

	for _, value := range []string{
		"tomorrow",
		"2026-11-30T11:00:00Z",
	} {
		_, err := executeCommandWithFactory(
			factory,
			func() time.Time { return now },
			"keys", "create",
			"--tenant", "tenant-a",
			"--name", "test",
			"--expires-at", value,
		)

		if err == nil {
			t.Fatalf(
				"expected invalid expiration error for %q",
				value,
			)
		}
	}

	if called {
		t.Fatal(
			"MongoDB store must not be opened for invalid command input",
		)
	}
}

func TestCreateKeyRequiresTenantAndName(t *testing.T) {
	testCases := [][]string{
		{"keys", "create", "--name", "test"},
		{"keys", "create", "--tenant", "tenant-a"},
	}

	for _, args := range testCases {
		_, err := executeCommandWithFactory(
			fakeFactory(&fakeAPIKeyStore{}, nil),
			time.Now,
			args...,
		)

		if err == nil {
			t.Fatalf(
				"expected validation error for args %v",
				args,
			)
		}
	}
}

func TestListKeysCommandShowsMetadataAndStatus(t *testing.T) {
	now := time.Date(
		2026, 11, 30, 12, 0, 0, 0, time.UTC,
	)

	expired := now.Add(-time.Hour)
	future := now.Add(time.Hour)
	revoked := now.Add(-time.Minute)

	store := &fakeAPIKeyStore{
		listed: []auth.APIKeyMetadata{
			{
				ID:        "key-active",
				TenantID:  "tenant-a",
				Name:      "Production",
				CreatedAt: now,
				ExpiresAt: &future,
			},
			{
				ID:        "key-expired",
				TenantID:  "tenant-b",
				Name:      "Old",
				CreatedAt: now,
				ExpiresAt: &expired,
			},
			{
				ID:        "key-revoked",
				TenantID:  "tenant-c",
				Name:      "Disabled",
				CreatedAt: now,
				RevokedAt: &revoked,
			},
		},
	}

	out, err := executeCommandWithFactory(
		fakeFactory(store, nil),
		func() time.Time { return now },
		"keys", "list",
	)

	if err != nil {
		t.Fatalf("execute list: %v", err)
	}

	expectedValues := []string{
		"key-active",
		"active",
		"key-expired",
		"expired",
		"key-revoked",
		"revoked",
		"TENANT",
		"EXPIRES",
	}

	for _, expected := range expectedValues {
		if !strings.Contains(out, expected) {
			t.Errorf(
				"output missing %q: %s",
				expected,
				out,
			)
		}
	}

	if strings.Contains(out, "key_hash") ||
		strings.Contains(out, "relay_live_") {
		t.Fatalf(
			"list output must never expose key material: %s",
			out,
		)
	}
}

func TestListKeysCommandEmpty(t *testing.T) {
	out, err := executeCommandWithFactory(
		fakeFactory(&fakeAPIKeyStore{}, nil),
		time.Now,
		"keys", "list",
	)

	if err != nil {
		t.Fatalf("execute list: %v", err)
	}

	if !strings.Contains(out, "No API keys found.") {
		t.Fatalf(
			"unexpected empty output: %q",
			out,
		)
	}
}

func TestRevokeKeyCommand(t *testing.T) {
	store := &fakeAPIKeyStore{}

	out, err := executeCommandWithFactory(
		fakeFactory(store, nil),
		time.Now,
		"keys", "revoke",
		"65b000000000000000000001",
	)

	if err != nil {
		t.Fatalf("execute revoke: %v", err)
	}

	if store.revokedID != "65b000000000000000000001" {
		t.Fatalf(
			"revoked ID = %q",
			store.revokedID,
		)
	}

	if !strings.Contains(out, "revoked") {
		t.Fatalf(
			"unexpected revoke output: %q",
			out,
		)
	}
}

func TestCommandsReturnStoreErrors(t *testing.T) {
	wantErr := errors.New("database unavailable")

	store := &fakeAPIKeyStore{
		issueErr:  wantErr,
		listErr:   wantErr,
		revokeErr: wantErr,
	}

	testCases := [][]string{
		{
			"keys", "create",
			"--tenant", "tenant-a",
			"--name", "test",
		},
		{"keys", "list"},
		{"keys", "revoke", "key-id"},
	}

	for _, args := range testCases {
		_, err := executeCommandWithFactory(
			fakeFactory(store, nil),
			time.Now,
			args...,
		)

		if err == nil ||
			!strings.Contains(err.Error(), wantErr.Error()) {
			t.Errorf(
				"args %v: error = %v, want %q",
				args,
				err,
				wantErr,
			)
		}
	}
}

func TestFactoryErrorIsReturned(t *testing.T) {
	wantErr := errors.New("MONGODB_URI is required")

	_, err := executeCommandWithFactory(
		fakeFactory(nil, wantErr),
		time.Now,
		"keys", "list",
	)

	if !errors.Is(err, wantErr) {
		t.Fatalf(
			"error = %v, want %v",
			err,
			wantErr,
		)
	}
}

func TestDisplayCellRemovesTerminalControlCharacters(t *testing.T) {
	got := displayCell("line\none\t\x1b[31mred\x1b[0m")

	if strings.ContainsAny(got, "\n\t\x1b") {
		t.Fatalf(
			"display cell contains terminal control characters: %q",
			got,
		)
	}
}
