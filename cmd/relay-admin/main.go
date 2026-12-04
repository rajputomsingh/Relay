package main

import (
	"fmt"
	"os"
	"time"

	"github.com/spf13/cobra"
)

const (
	defaultMongoDatabase = "relay"
	connectTimeout       = 10 * time.Second
	operationTimeout     = 10 * time.Second
	disconnectTimeout    = 5 * time.Second
)

func main() {
	root := newRootCommand(mongoAPIKeyStoreFactory, time.Now)
	if err := root.Execute(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func newRootCommand(factory apiKeyStoreFactory, now func() time.Time) *cobra.Command {
	root := &cobra.Command{
		Use:           "relay-admin",
		Short:         "Operator tools for managing Relay",
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.AddCommand(
		newKeysCommand(factory, now),
		newMigrateTenantCommand(mongoMigrationDatabaseFactory),
	)
	return root
}
