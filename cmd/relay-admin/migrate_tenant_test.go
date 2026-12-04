package main

import (
	"bytes"
	"strings"
	"testing"

	"github.com/rajputomsingh/relay/internal/database"
)

func TestRequiredTenantID(t *testing.T) {
	tests := []struct {
		name    string
		input   string
		want    string
		wantErr bool
	}{
		{name: "trims value", input: " tenant-acme ", want: "tenant-acme"},
		{name: "rejects empty", input: "  ", wantErr: true},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := requiredTenantID(test.input)
			if (err != nil) != test.wantErr {
				t.Fatalf("requiredTenantID() error = %v, wantErr %v", err, test.wantErr)
			}
			if got != test.want {
				t.Fatalf("requiredTenantID() = %q, want %q", got, test.want)
			}
		})
	}
}

func TestWriteTenantMigrationReport(t *testing.T) {
	report := database.LegacyTenantBackfillReport{
		TenantID:    "tenant-acme",
		SafeToApply: false,
		Complete:    false,
		Collections: []database.LegacyTenantCollectionReport{{
			Collection: "events",
			Total:      4,
			Owned:      2,
			Unowned:    1,
			Invalid:    1,
			TenantIDs:  []string{"tenant-acme", "tenant-other"},
		}},
		Blockers: []string{"unowned records coexist with records owned by another tenant"},
	}

	var output bytes.Buffer
	if err := writeTenantMigrationReport(&output, report); err != nil {
		t.Fatalf("writeTenantMigrationReport() error = %v", err)
	}
	for _, expected := range []string{"Tenant: tenant-acme", "events", "Status: BLOCKED"} {
		if !strings.Contains(output.String(), expected) {
			t.Fatalf("report output missing %q: %s", expected, output.String())
		}
	}
	if strings.Contains(output.String(), "Status: SAFE TO APPLY") {
		t.Fatalf("blocked report unexpectedly says SAFE TO APPLY: %s", output.String())
	}
	if !strings.Contains(output.String(), "Status: BLOCKED") {
		t.Fatalf("report should show BLOCKED: %s", output.String())
	}
}
