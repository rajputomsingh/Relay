# Legacy Tenant Ownership Migration

This migration assigns an explicit `tenant_id` to legacy records in the shared
MongoDB collections used by Relay: `events`, `endpoints`, `deliveries`, and
`delivery_attempts`.

It is intended only for a database whose unowned records are known to belong to
one legacy tenant. It is not a tenant-discovery mechanism and must not be used
to guess ownership in a database containing unowned records from multiple
tenants.

## Safety requirements

Before running the migration:

1. Take a MongoDB backup and verify that it can be restored.
2. Stop every Relay API instance, worker, scheduler, and background process
   that can write to this database. Keep them stopped until verification and
   index setup are complete.
3. Confirm from deployment history and operator records that the unowned
   legacy records belong to exactly one tenant.
4. Use a MongoDB identity with the required read and update permissions, and
   restrict access to the operator machine.

The command never deletes records. It preserves every non-empty `tenant_id`.
It refuses to apply when it finds malformed `tenant_id` values or when
unowned records coexist with records owned by a different tenant. Resolve
those cases manually from authoritative records; do not override the guard.

## Configuration

The admin CLI reads `MONGODB_URI` and optional `MONGODB_DATABASE` from the
process environment or the repository's `.env` file. The database defaults to
`relay`.

```powershell
$env:MONGODB_URI = "mongodb://127.0.0.1:27017"
$env:MONGODB_DATABASE = "relay"
```

Use the actual production connection string only from a trusted operator
environment. Do not commit credentials or paste them into issues or logs.

## Build

From the repository root:

```powershell
go build -o .\bin\relay-admin.exe .\cmd\relay-admin
```

## 1. Plan (read-only)

Choose the legacy tenant ID from the deployment's authoritative configuration.
Do not invent a tenant ID for the migration.

```powershell
.\bin\relay-admin.exe migrate-tenant plan --tenant tenant-acme
```

The plan reports document totals, already-owned records, records eligible for
backfill, malformed values, and tenant IDs observed in each collection. The
command does not modify MongoDB. Review every row and stop if the plan reports
`BLOCKED` or a blocker.

## 2. Apply

Only after the backup, maintenance stop, and single-tenant ownership checks are
complete:

```powershell
.\bin\relay-admin.exe migrate-tenant apply --tenant tenant-acme --confirm-single-tenant
```

The confirmation flag is an explicit operator acknowledgement; it does not
replace the preflight checks. The command backfills only documents where
`tenant_id` is absent, null, or a blank string. Existing tenant IDs are never
overwritten.

The operation is resumable across collections. If it stops partway through,
keep Relay stopped, run `plan` again, inspect the report, and rerun `apply`.
The updates are idempotent and only target records that remain unowned.

## 3. Verify

```powershell
.\bin\relay-admin.exe migrate-tenant verify --tenant tenant-acme
```

Verification passes only when all four collections contain valid tenant
ownership and there are no unowned or malformed records. Other valid tenant IDs
may exist in the database; they are preserved and are not expected to equal the
legacy tenant ID.

## After migration

1. Resolve any known same-tenant duplicate endpoint names or event idempotency
   keys before creating tenant-scoped unique indexes.
2. Start Relay and allow its index setup/readiness checks to complete. Confirm
   all required indexes are present and readiness is healthy.
3. Confirm the API-key authentication rollout has been completed separately
   before relying on tenant-scoped API keys in production.
4. Re-enable workers and background processes, then perform a smoke test using
   keys belonging to at least two tenants where available.

## Rollback and recovery

There is no automatic reverse command: after assignment, the database alone
cannot prove which tenant should own a record if ownership was incorrectly
assigned. For a wrong-tenant assignment, stop all writers and restore the
verified pre-migration backup, then reassess the ownership evidence. Do not
bulk-unset `tenant_id` as a rollback strategy.

For an interrupted but correctly scoped migration, do not restore or clear
fields automatically. Re-run `plan`, resolve any reported blocker, and rerun
`apply`; the command is designed to resume safely.
