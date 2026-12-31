# Relay v1.5.0: Production Reliability, Security and Distributed Delivery

Relay v1.5.0 strengthens outbound webhook security, improves distributed rate-limit coordination, and makes worker shutdown behavior more reliable and testable.

## Highlights

### Outbound SSRF hardening

- Centralized URL and destination validation.
- Rejects private, loopback, link-local, reserved and mapped address ranges.
- Checks DNS-resolved destinations and validates the peer address at dial time to reduce DNS-rebinding risk.
- Prevents proxy configuration from bypassing the protected dial path.
- Revalidates endpoint URLs before delivery.
- Blocks unsafe redirects.

See PR #232.

### Cluster-wide endpoint rate limiting

- Adds a MongoDB-backed token bucket shared by Relay worker instances.
- Uses an atomic MongoDB update so instances coordinate consumption of the same endpoint limit.
- Keeps process-local rate limiting as the default.
- Falls back to a local limiter if MongoDB rate-limit operations fail. This is intentionally fail-open and may temporarily exceed the aggregate configured rate.

Enable with:

```env
RELAY_CLUSTER_RATE_LIMIT=true
```

See PRs #234, #235 and #236.

### More reliable worker shutdown

- Adds real-process SIGTERM coverage for shutdown behavior.
- Corrects cancellation accounting so interrupted attempts with a known outcome are recorded and returned to pending with a retry scheduled.
- Attempts with an ambiguous outcome remain recoverable through lease expiry and reclamation.
- Preserves at-least-once delivery semantics. Downstream consumers should use idempotency protection.

See PRs #238 and #241.

### MongoDB contention benchmark

Adds a benchmark for mixed ingestion and delivery workloads, including pool contention and queue-depth observations.

The 30-second follow-up at 400 offered events per second measured approximately 399.97 ingested events per second. With 1,600 initial pending deliveries, one run delivered 134.70 deliveries per second overall and ended with 9,559 queued deliveries. From an empty queue at the same offered rate, delivery measured 399.87 per second.

These are observations from a local standalone MongoDB benchmark, not production capacity guarantees. See PR #237 and `docs/benchmarks/mongo-contention.md`.

## Additional Changes

- Preserves legacy API-key compatibility (`v1=` signature compatibility). See PR #214.
- Adds Python SDK CI coverage. See PR #215.
- Removes obsolete configuration. See PR #233.
- Documents Python HMAC webhook verification. See PR #240.

## Configuration

| Variable                   | Default | Description                                                                     |
| -------------------------- | ------- | ------------------------------------------------------------------------------- |
| `RELAY_CLUSTER_RATE_LIMIT` | `false` | Enables MongoDB-backed aggregate endpoint rate limiting across Relay instances. |

Cluster rate limiting requires all participating Relay instances to use the same MongoDB deployment and database. When disabled, each process enforces its own local endpoint limit.

For Docker Compose deployments, ensure the Relay service forwards the variable:

```yaml
environment:
  - RELAY_CLUSTER_RATE_LIMIT=${RELAY_CLUSTER_RATE_LIMIT:-false}
```

## Compatibility

- No intentional breaking API changes are included in this release.
- Existing process-local endpoint rate limiting remains the default.
- Legacy API-key compatibility is retained.
- Cluster-wide rate limiting is opt-in.

## Known Limitations

- MongoDB-backed rate limiting falls back to process-local limiting on MongoDB errors. Aggregate enforcement is not guaranteed during an outage.
- Terminal failed deliveries still require manual replay after the downstream service recovers.
- Benchmark results are workload- and environment-specific and must not be treated as universal capacity limits.
- Whole-process SIGTERM tests are platform-dependent, skip on Windows and require a MongoDB test instance.
- Relay does not provide cross-region MongoDB failover independently of the configured MongoDB topology.

## Validation

Before publishing the release, run:

```bash
go build ./...
go vet ./...
go test -count=1 ./...
golangci-lint run --config=.golangci.yml ./...
docker compose config
git diff --check
```

Run MongoDB integration and process-shutdown tests in an environment with the required MongoDB test configuration. Confirm the final GitHub Actions run is green before publishing the tag.

## Contributors and Changes

- #214: CLI signature compatibility.
- #215: Python SDK CI.
- #232: SSRF hardening.
- #233: Dead configuration cleanup.
- #234, #235, #236: Cluster-wide rate limiting.
- #237: MongoDB contention benchmark.
- #238: Real-process SIGTERM shutdown tests.
- #240: Python HMAC verification documentation.
- #241: Cancellation and attempt-counter correction.
