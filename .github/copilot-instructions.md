# Copilot Instructions for Relay

These instructions apply to code changes and pull-request reviews in
this repository. Treat the implementation, tests, API specification, and
maintained documentation as the source of truth. Do not assume behavior
from this file when the code says otherwise; call out discrepancies
instead of silently choosing one.

## Project context

Relay is a self-hosted webhook delivery service written in Go. It
accepts events over HTTP, persists events and delivery state in MongoDB,
and delivers webhooks asynchronously through background workers.

Key project characteristics:

-   Go version: `1.27.0` (see `go.mod`).
-   Persistence: MongoDB using the v2 Go driver
    (`go.mongodb.org/mongo-driver/v2`).
-   HTTP API and background delivery workers are separate
    responsibilities.
-   Delivery is at-least-once. Receivers must be able to tolerate
    duplicate delivery.
-   Delivery coordination uses expiring leases and fencing so abandoned
    work can be reclaimed without allowing stale workers to overwrite
    newer results.
-   The repository includes Go, Node.js/TypeScript, and Python SDKs, a
    CLI, deployment assets, and API documentation.

Before changing a subsystem, inspect its neighboring implementation,
interfaces, tests, and relevant docs. Do not infer package
responsibilities or runtime wiring from filenames alone.

## Highest-priority review areas

Prioritize correctness, security, data isolation, and delivery
reliability over style preferences.

### 1. Tenant isolation and authorization

-   Derive tenant identity from the trusted authentication and
    tenant-resolution path. Never trust a tenant ID supplied in an
    untrusted request body, query parameter, or header unless the
    existing protocol explicitly defines and validates it.
-   Every tenant-owned database read, update, delete, and delivery
    lookup must be scoped to the authenticated tenant.
-   Check that tenant scope is preserved across handlers, service/store
    boundaries, background jobs, event replay, and asynchronous worker
    execution.
-   Do not weaken authorization checks or introduce fallback behavior
    that silently crosses tenant boundaries.
-   When adding a database query or update, verify both its tenant
    predicate and its behavior when no matching tenant-owned record
    exists.
-   Treat tenant identifiers and API credentials as sensitive
    operational data; do not log secrets.

### 2. Outbound HTTP and SSRF protection

-   Treat every webhook destination as untrusted, including URLs loaded
    from MongoDB, bootstrap configuration, redirects, DNS results, and
    other sources.
-   Preserve the centralized SSRF policy in `internal/security` and
    inspect its callers before changing URL validation or outbound
    transport behavior.
-   Validate literal IP addresses and resolved addresses against the
    repository's destination policy. Do not rely on hostname validation
    alone.
-   Enforce destination checks at connection time as well as
    registration/configuration time so DNS rebinding cannot bypass
    validation.
-   Ensure redirects, proxies, custom transports, alternate dial paths,
    and address-family fallbacks cannot bypass the intended destination
    policy.
-   Keep the default deny-private behavior intact. The
    `RELAY_WEBHOOK_URL_ALLOW_PRIVATE` setting is a global trust-boundary
    override for tenant endpoints; never reinterpret it as a
    per-endpoint permission or enable it implicitly.
-   Add tests for both validation-time and dial-time behavior when
    changing this area. Include DNS rebinding or equivalent
    resolver-controlled cases where relevant.
-   Do not add new outbound network paths without explicit timeouts,
    context cancellation, and destination-policy review.

### 3. Delivery workers, leases, and concurrency

-   Preserve lease ownership and fencing invariants. A worker must not
    finalize, reschedule, or overwrite a delivery unless it still owns
    the current lease/token according to the existing store contract.
-   Make claim, renewal, completion, failure, retry, and release
    transitions safe under concurrent workers and process crashes.
-   Keep worker concurrency and resource usage bounded. Avoid unbounded
    goroutines, queues, retries, or waits.
-   Ensure shutdown stops new work, allows in-flight work only within
    the configured shutdown deadline, and closes dependencies only after
    workers have stopped using them.
-   Do not introduce duplicate cleanup/disconnect paths or unbounded
    background contexts during shutdown.
-   Rate-limit deferrals must not consume delivery attempts unless the
    established contract explicitly says otherwise. Avoid repeatedly
    reclaiming a throttled delivery in a tight loop or starving healthy
    endpoints.
-   Preserve retry semantics, attempt limits, jitter, and downstream
    `Retry-After` handling. Treat changes to these behaviors as
    API/operational behavior changes and add regression tests.
-   Be explicit about which errors are retryable and which are terminal.
    Do not retry permanent validation or authorization failures
    indefinitely.

### 4. MongoDB persistence and consistency

-   Use the MongoDB v2 driver APIs and existing repository abstractions
    consistently.
-   Pass request or worker contexts to database operations; do not
    replace cancellable contexts with `context.Background()` except for
    deliberately bounded cleanup paths.
-   Review filters, updates, sort order, and indexes together. A correct
    update must preserve tenant scope and lease/fencing conditions.
-   Consider duplicate-key races, idempotency, concurrent claims,
    partial failures, and process restarts.
-   Keep schema and index changes compatible with existing data and
    deployment behavior. Document migrations or operational steps when
    needed.
-   Do not assume multi-document operations are atomic unless the
    implementation explicitly uses a transaction or another proven
    coordination mechanism.
-   Avoid N+1 queries and unbounded result sets in list or worker paths.

### 5. API and SDK compatibility

-   Preserve established HTTP status codes, response shapes, error
    formats, authentication requirements, and idempotency behavior
    unless a change is intentional and documented.
-   Check the API specification and existing handler tests when changing
    endpoints.
-   If an API contract changes, update the relevant OpenAPI/Swagger
    source and affected SDKs or clearly explain why SDK changes are
    unnecessary.
-   Keep Node.js/TypeScript and Python SDK behavior aligned with the
    documented API. Do not invent fields, defaults, or endpoint
    behavior.
-   Validate external input at the boundary and return safe, actionable
    errors without leaking credentials, internal addresses, stack
    traces, or database details.

## Go implementation standards

-   Follow idiomatic Go and the patterns already established in the
    touched package.
-   Keep changes focused and avoid unrelated refactors in bug-fix PRs.
-   Handle errors explicitly. Do not ignore errors, use empty error
    branches, or conceal failures with broad fallbacks.
-   Wrap errors with useful operation context while preserving
    `errors.Is`/`errors.As` behavior where callers depend on it.
-   Use context-aware APIs for network and database operations.
-   Make goroutine ownership, cancellation, and shutdown behavior clear.
-   Avoid mutable package-level state and unnecessary dependencies.
-   Prefer small interfaces at the point of use and avoid abstractions
    that do not simplify the code.
-   Keep exported identifiers documented where appropriate.
-   Format Go code with `gofmt`; do not manually reformat unrelated
    files.

## Testing expectations

When behavior changes, add or update tests that demonstrate the behavior
and protect against regressions.

Prefer:

-   Table-driven unit tests for validation and configuration boundaries.
-   Handler tests for HTTP status codes, authentication, tenant
    isolation, and response contracts.
-   Store tests for tenant-scoped filters, atomic transitions, lease
    fencing, and duplicate-key behavior.
-   Worker tests for retries, cancellation, shutdown, rate limiting, DNS
    rebinding, and stale lease ownership.
-   Deterministic fakes or controlled test servers/resolvers instead of
    public network dependencies.
-   Regression tests that fail on the old behavior and pass on the
    intended behavior.

Do not weaken, delete, skip, or loosen an existing test merely to make a
change pass. If a test is obsolete, explain the changed contract and
replace its coverage.

MongoDB-backed integration tests may require `MONGODB_TEST_URI`. If
integration tests are skipped because the variable or service is
unavailable, state that clearly; do not report them as passed.

## Validation commands

Run the relevant focused tests first, then the repository validation
gate when practical:

``` bash
make lint
go test ./...
go vet ./...
go build ./...
git diff --check
```

The repository pins `golangci-lint` to v2.15.0. Use the version and
configuration specified by the repository; do not silently substitute a
different linter version.

For security, configuration, and handler changes, the focused test
command is:

``` bash
go test ./internal/config ./internal/security ./internal/handlers -count=1
```

For delivery integration tests, configure `MONGODB_TEST_URI` as
described in `CONTRIBUTING.md`.

Never claim a command passed unless it was actually run and its result
was observed. Distinguish local checks from GitHub Actions results and
skipped jobs.

## Configuration and documentation

-   Treat `.env.example`, configuration parsing/validation, deployment
    docs, Compose files, and runtime consumers as one configuration
    surface.
-   When adding, renaming, or removing a setting, trace it from parsing
    through validation to every runtime consumer.
-   Do not add a configuration variable that has no runtime effect.
-   Document defaults, accepted values, security implications, and
    whether a setting is global or tenant-scoped.
-   Keep examples free of real credentials, private endpoints, and
    production secrets.
-   Update operational docs when changing retries, timeouts, worker
    behavior, metrics, deployment, or security boundaries.

## Pull-request review guidance

When reviewing a PR:

1.  Read the full diff and inspect the surrounding code for every
    changed security- or concurrency-sensitive path.
2.  Trace configuration and data flow end to end; do not accept a change
    based only on its description or tests.
3.  Look for concrete bugs, regressions, race conditions, authorization
    gaps, unsafe defaults, and missing failure-path tests.
4.  Report only actionable findings supported by the code. Do not invent
    vulnerabilities or treat speculative edge cases as confirmed
    exploits.
5.  Put the most severe issue first. For each finding, identify the
    affected file/location, explain the failure scenario and impact, and
    state the smallest practical fix.
6.  Separate blocking correctness/security issues from non-blocking
    suggestions. Avoid style-only comments unless they materially affect
    maintainability or correctness.
7.  Verify whether tests actually cover the claimed behavior, including
    negative cases and default configuration.
8.  If no actionable issue is found, say so and mention meaningful
    coverage gaps or checks that were not run.

Do not approve or recommend merging solely because CI is green. CI
passing is necessary but does not prove tenant isolation, SSRF
resistance, lease correctness, or safe shutdown.

## Scope and uncertainty

-   Do not assume a feature exists because it appears in the README or
    an issue; verify the implementation.
-   Do not silently change public behavior, configuration defaults,
    persistence formats, or security policy.
-   If requirements are ambiguous or a safe implementation depends on an
    architectural decision, explain the uncertainty and ask for
    clarification rather than inventing a contract.
-   Do not include secrets, real customer data, or sensitive operational
    details in code, tests, logs, examples, or review comments.
