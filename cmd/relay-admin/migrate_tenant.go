package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/joho/godotenv"
	"github.com/rajputomsingh/relay/internal/database"
	"github.com/spf13/cobra"
	"go.mongodb.org/mongo-driver/v2/mongo"
	"go.mongodb.org/mongo-driver/v2/mongo/options"
	"go.mongodb.org/mongo-driver/v2/mongo/readpref"
)

type migrationDatabaseFactory func(context.Context) (*mongo.Database, func() error, error)

type migrationAction func(context.Context, *mongo.Database) error

func newMigrateTenantCommand(factory migrationDatabaseFactory) *cobra.Command {
	command := &cobra.Command{
		Use:   "migrate-tenant",
		Short: "Inspect and migrate legacy records to tenant ownership",
	}
	command.AddCommand(
		newTenantMigrationPlanCommand(factory),
		newTenantMigrationApplyCommand(factory),
		newTenantMigrationVerifyCommand(factory),
	)
	return command
}

func newTenantMigrationPlanCommand(factory migrationDatabaseFactory) *cobra.Command {
	var tenantID string
	command := &cobra.Command{
		Use:   "plan",
		Short: "Show a read-only tenant migration plan",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := requiredTenantID(tenantID)
			if err != nil {
				return err
			}
			return withMigrationDatabase(cmd.Context(), factory, func(ctx context.Context, db *mongo.Database) error {
				report, err := database.InspectLegacyTenantBackfill(ctx, db, id)
				if err != nil {
					return err
				}
				if err := writeTenantMigrationReport(cmd.OutOrStdout(), report); err != nil {
					return err
				}
				if !report.SafeToApply {
					return errors.New("migration plan is blocked; no data was changed")
				}
				return nil
			})
		},
	}
	command.Flags().StringVar(&tenantID, "tenant", "", "Legacy tenant ID to assign to unowned records (required)")
	return command
}

func newTenantMigrationApplyCommand(factory migrationDatabaseFactory) *cobra.Command {
	var tenantID string
	var confirmed bool
	command := &cobra.Command{
		Use:   "apply",
		Short: "Backfill unowned records to one confirmed legacy tenant",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := requiredTenantID(tenantID)
			if err != nil {
				return err
			}
			if !confirmed {
				return errors.New("--confirm-single-tenant is required; stop all Relay instances and confirm this database's unowned records belong to one legacy tenant")
			}
			return withMigrationDatabase(cmd.Context(), factory, func(ctx context.Context, db *mongo.Database) error {
				report, err := database.ApplyLegacyTenantBackfill(ctx, db, id)
				writeErr := writeTenantMigrationReport(cmd.OutOrStdout(), report)
				if err != nil {
					return err
				}
				return writeErr
			})
		},
	}
	command.Flags().StringVar(&tenantID, "tenant", "", "Legacy tenant ID to assign to unowned records (required)")
	command.Flags().BoolVar(&confirmed, "confirm-single-tenant", false, "Confirm the unowned records belong to one legacy tenant")
	return command
}

func newTenantMigrationVerifyCommand(factory migrationDatabaseFactory) *cobra.Command {
	var tenantID string
	command := &cobra.Command{
		Use:   "verify",
		Short: "Verify all legacy records have valid tenant ownership",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			id, err := requiredTenantID(tenantID)
			if err != nil {
				return err
			}
			return withMigrationDatabase(cmd.Context(), factory, func(ctx context.Context, db *mongo.Database) error {
				report, err := database.InspectLegacyTenantBackfill(ctx, db, id)
				if err != nil {
					return err
				}
				if err := writeTenantMigrationReport(cmd.OutOrStdout(), report); err != nil {
					return err
				}
				if !report.Complete {
					return errors.New("tenant ownership verification failed")
				}
				return nil
			})
		},
	}
	command.Flags().StringVar(&tenantID, "tenant", "", "Legacy tenant ID used for the migration (required)")
	return command
}

func requiredTenantID(value string) (string, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return "", errors.New("--tenant is required")
	}
	return value, nil
}

func withMigrationDatabase(
	parent context.Context,
	factory migrationDatabaseFactory,
	action migrationAction,
) (resultErr error) {
	if factory == nil {
		return errors.New("migration database is not configured")
	}
	connectCtx, cancelConnect := context.WithTimeout(parent, connectTimeout)
	defer cancelConnect()

	db, closeDB, err := factory(connectCtx)
	if err != nil {
		return err
	}
	if closeDB != nil {
		defer func() {
			if err := closeDB(); err != nil && resultErr == nil {
				resultErr = fmt.Errorf("close MongoDB connection: %w", err)
			}
		}()
	}

	opCtx, cancelOperation := context.WithTimeout(parent, 2*time.Minute)
	defer cancelOperation()
	return action(opCtx, db)
}

func mongoMigrationDatabaseFactory(ctx context.Context) (*mongo.Database, func() error, error) {
	if err := godotenv.Load(); err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, nil, fmt.Errorf("load .env configuration: %w", err)
	}

	uri := strings.TrimSpace(os.Getenv("MONGODB_URI"))
	if uri == "" {
		return nil, nil, errors.New("MONGODB_URI is required")
	}
	databaseName := strings.TrimSpace(os.Getenv("MONGODB_DATABASE"))
	if databaseName == "" {
		databaseName = defaultMongoDatabase
	}

	client, err := mongo.Connect(
		options.Client().
			ApplyURI(uri).
			SetAppName("relay-admin-migrate-tenant").
			SetServerSelectionTimeout(5 * time.Second),
	)
	if err != nil {
		return nil, nil, errors.New("initialize MongoDB connection failed; verify MONGODB_URI")
	}
	if err := client.Ping(ctx, readpref.Primary()); err != nil {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
		defer cancel()
		_ = client.Disconnect(disconnectCtx)
		return nil, nil, errors.New("MongoDB connection failed; verify connectivity and credentials")
	}

	db := client.Database(databaseName)
	closeDB := func() error {
		disconnectCtx, cancel := context.WithTimeout(context.Background(), disconnectTimeout)
		defer cancel()
		return client.Disconnect(disconnectCtx)
	}
	return db, closeDB, nil
}

func writeTenantMigrationReport(out io.Writer, report database.LegacyTenantBackfillReport) error {
	if _, err := fmt.Fprintf(out, "Tenant: %s\n", displayCell(report.TenantID)); err != nil {
		return err
	}
	writer := tabwriter.NewWriter(out, 0, 4, 2, ' ', 0)
	if _, err := fmt.Fprintln(writer, "COLLECTION\tTOTAL\tOWNED\tTO_BACKFILL\tINVALID\tOBSERVED TENANTS"); err != nil {
		return err
	}
	for _, item := range report.Collections {
		tenants := "-"
		if len(item.TenantIDs) > 0 {
			tenants = strings.Join(item.TenantIDs, ",")
		}
		if _, err := fmt.Fprintf(
			writer,
			"%s\t%d\t%d\t%d\t%d\t%s\n",
			displayCell(item.Collection),
			item.Total,
			item.Owned,
			item.Unowned,
			item.Invalid,
			displayCell(tenants),
		); err != nil {
			return err
		}
	}
	if err := writer.Flush(); err != nil {
		return err
	}
	status := "BLOCKED"
	if report.Complete {
		status = "COMPLETE"
	} else if report.SafeToApply {
		status = "SAFE TO APPLY"
	}
	if _, err := fmt.Fprintf(out, "Status: %s\n", status); err != nil {
		return err
	}
	for _, blocker := range report.Blockers {
		if _, err := fmt.Fprintf(out, "Blocker: %s\n", displayCell(blocker)); err != nil {
			return err
		}
	}
	return nil
}
