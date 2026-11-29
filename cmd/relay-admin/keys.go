package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/rajputomsingh/relay/internal/auth"
	"github.com/rajputomsingh/relay/internal/tenant"
	"github.com/spf13/cobra"
)

type apiKeyStore interface {
	Issue(context.Context, tenant.TenantID, string, *time.Time) (auth.IssuedAPIKey, error)
	List(context.Context) ([]auth.APIKeyMetadata, error)
	Revoke(context.Context, string) error
}

type apiKeyStoreFactory func(context.Context) (apiKeyStore, func() error, error)

type commandAction func(context.Context, apiKeyStore) error

func newKeysCommand(factory apiKeyStoreFactory, now func() time.Time) *cobra.Command {
	keys := &cobra.Command{
		Use:   "keys",
		Short: "Manage tenant-scoped API keys",
	}
	keys.AddCommand(
		newCreateKeyCommand(factory, now),
		newListKeysCommand(factory, now),
		newRevokeKeyCommand(factory),
	)
	return keys
}

func newCreateKeyCommand(factory apiKeyStoreFactory, now func() time.Time) *cobra.Command {
	var tenantID string
	var name string
	var expiresAt string

	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a tenant-scoped API key",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			tenantID = strings.TrimSpace(tenantID)
			name = strings.TrimSpace(name)
			if tenantID == "" {
				return errors.New("--tenant is required")
			}
			if name == "" {
				return errors.New("--name is required")
			}

			var expiration *time.Time
			if strings.TrimSpace(expiresAt) != "" {
				parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(expiresAt))
				if err != nil {
					return fmt.Errorf("invalid --expires-at value: use RFC3339, for example 2027-01-31T18:00:00Z")
				}
				parsed = parsed.UTC()
				if !parsed.After(now()) {
					return errors.New("--expires-at must be in the future")
				}
				expiration = &parsed
			}

			return withAPIKeyStore(cmd.Context(), factory, func(ctx context.Context, store apiKeyStore) error {
				issued, err := store.Issue(ctx, tenant.TenantID(tenantID), name, expiration)
				if err != nil {
					return fmt.Errorf("create API key: %w", err)
				}
				return writeIssuedKey(cmd.OutOrStdout(), issued)
			})
		},
	}

	cmd.Flags().StringVar(&tenantID, "tenant", "", "Tenant ID that owns this key (required)")
	cmd.Flags().StringVar(&name, "name", "", "Human-readable key name (required)")
	cmd.Flags().StringVar(&expiresAt, "expires-at", "", "Optional expiration timestamp in RFC3339 format")
	return cmd
}

func writeIssuedKey(out io.Writer, issued auth.IssuedAPIKey) error {
	if _, err := fmt.Fprintln(out, "API key created successfully."); err != nil {
		return err
	}
	if _, err := fmt.Fprintf(
		out,
		"ID: %s\nTenant: %s\nName: %s\n",
		displayCell(issued.ID),
		displayCell(string(issued.TenantID)),
		displayCell(issued.Name),
	); err != nil {
		return err
	}
	if issued.ExpiresAt == nil {
		if _, err := fmt.Fprintln(out, "Expires: never"); err != nil {
			return err
		}
	} else if _, err := fmt.Fprintf(out, "Expires: %s\n", issued.ExpiresAt.UTC().Format(time.RFC3339)); err != nil {
		return err
	}
	if _, err := fmt.Fprintln(out, "\nCopy this secret now. It will not be shown again:"); err != nil {
		return err
	}
	_, err := fmt.Fprintln(out, issued.Secret)
	return err
}

func newListKeysCommand(factory apiKeyStoreFactory, now func() time.Time) *cobra.Command {
	return &cobra.Command{
		Use:   "list",
		Short: "List API key metadata",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return withAPIKeyStore(cmd.Context(), factory, func(ctx context.Context, store apiKeyStore) error {
				keys, err := store.List(ctx)
				if err != nil {
					return fmt.Errorf("list API keys: %w", err)
				}
				return writeKeyList(cmd.OutOrStdout(), keys, now())
			})
		},
	}
}

func writeKeyList(out io.Writer, keys []auth.APIKeyMetadata, now time.Time) error {
	if len(keys) == 0 {
		_, err := fmt.Fprintln(out, "No API keys found.")
		return err
	}

	writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "ID\tTENANT\tNAME\tCREATED\tEXPIRES\tSTATUS"); err != nil {
		return err
	}
	for _, key := range keys {
		expires := "never"
		if key.ExpiresAt != nil {
			expires = key.ExpiresAt.UTC().Format(time.RFC3339)
		}
		if _, err := fmt.Fprintf(
			writer,
			"%s\t%s\t%s\t%s\t%s\t%s\n",
			displayCell(key.ID),
			displayCell(string(key.TenantID)),
			displayCell(key.Name),
			key.CreatedAt.UTC().Format(time.RFC3339),
			expires,
			apiKeyStatus(key, now),
		); err != nil {
			return err
		}
	}
	return writer.Flush()
}

// displayCell prevents stored metadata from injecting control characters into
// the terminal table (for example, tabs, newlines, or terminal escape codes).
func displayCell(value string) string {
	return strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return ' '
		}
		return r
	}, value)
}

func apiKeyStatus(key auth.APIKeyMetadata, now time.Time) string {
	if key.RevokedAt != nil {
		return "revoked"
	}
	if key.ExpiresAt != nil && !key.ExpiresAt.After(now) {
		return "expired"
	}
	return "active"
}

func newRevokeKeyCommand(factory apiKeyStoreFactory) *cobra.Command {
	return &cobra.Command{
		Use:   "revoke <key-id>",
		Short: "Revoke an API key",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			id := strings.TrimSpace(args[0])
			if id == "" {
				return errors.New("key ID is required")
			}
			return withAPIKeyStore(cmd.Context(), factory, func(ctx context.Context, store apiKeyStore) error {
				if err := store.Revoke(ctx, id); err != nil {
					return fmt.Errorf("revoke API key: %w", err)
				}
				_, err := fmt.Fprintf(cmd.OutOrStdout(), "API key %s revoked (or already revoked).\n", id)
				return err
			})
		},
	}
}

func withAPIKeyStore(
	parent context.Context,
	factory apiKeyStoreFactory,
	action commandAction,
) (resultErr error) {
	if factory == nil {
		return errors.New("API key store is not configured")
	}
	connectCtx, cancelConnect := context.WithTimeout(parent, connectTimeout)
	defer cancelConnect()

	store, closeStore, err := factory(connectCtx)
	if err != nil {
		return err
	}
	if closeStore != nil {
		defer func() {
			if err := closeStore(); err != nil && resultErr == nil {
				resultErr = fmt.Errorf("close MongoDB connection: %w", err)
			}
		}()
	}

	opCtx, cancelOperation := context.WithTimeout(parent, operationTimeout)
	defer cancelOperation()
	return action(opCtx, store)
}
