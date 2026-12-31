# Production-Readiness Audit

Status: v1.5.0 release candidate. Replace this status with the final commit SHA when the document is committed.

This document records Relay's production-readiness posture. Claims are tied to implementation paths, tests, or documented limitations.

Legend: ✅ verified by test or code path; ⚠️ documented limitation; ❌ confirmed gap.

## Authentication

| Check                                      | Status | Evidence                                         |
| ------------------------------------------ | ------ | ------------------------------------------------ |
| Write endpoints require Bearer token       | ✅     | `internal/handlers/events.go`                    |
| Read endpoints require Bearer token        | ✅     | Event, inspection, metrics and endpoint handlers |
| Constant-time key comparison               | ✅     | `subtle.ConstantTimeCompare`                     |
| Missing, incorrect and empty keys rejected | ✅     | Handler authentication tests                     |
| API key never logged                       | ✅     | `cmd/relay/main.go` logs generic error types     |
| Health endpoints public                    | ✅     | `/healthz` and `/readyz` intentionally skip auth |

## Request Validation

| Check                                       | Status | Evidence                                                      |
| ------------------------------------------- | ------ | ------------------------------------------------------------- |
| Request body bounded                        | ✅     | `http.MaxBytesReader`                                         |
| Unknown JSON fields rejected                | ✅     | `decoder.DisallowUnknownFields()`                             |
| Exactly one JSON object enforced            | ✅     | Second decode must return `io.EOF`                            |
| Required fields validated                   | ✅     | Event handler tests                                           |
| Idempotency-Key bounded to 1-128 characters | ✅     | Request validation                                            |
| Endpoint URL validated                      | ✅     | `internal/endpoints/endpoint.go`, `internal/security/ssrf.go` |
| Endpoint name bounded to 200 characters     | ✅     | Request validation                                            |

## Outbound SSRF Protection

| Check                                           | Status | Evidence                                                           |
| ----------------------------------------------- | ------ | ------------------------------------------------------------------ |
| Non-public and mapped IPs rejected              | ✅     | `TestValidateAddr`                                                 |
| Internal and metadata hostnames rejected        | ✅     | Endpoint SSRF tests                                                |
| DNS-resolved private targets rejected           | ✅     | Resolver and endpoint-load tests                                   |
| Endpoint update SSRF rejected                   | ✅     | `TestEndpointsRejectsSSRFOnCreateAndUpdate`                        |
| Worker dialer blocks SSRF and DNS rebinding     | ✅     | `TestWorkerHTTPClientBlocksSSRFAndDNSRebinding`                    |
| Claim-time URL re-validation                    | ✅     | `Worker.claim`                                                     |
| Private-network override is explicit and global | ⚠️     | `RELAY_WEBHOOK_URL_ALLOW_PRIVATE` disables checks for every tenant |

## Payload Limits

| Check                           | Status | Evidence                          |
| ------------------------------- | ------ | --------------------------------- |
| Event body limited to 1 MiB     | ✅     | `maxEventBody = 1 << 20`          |
| Attempt limit bounded to 100    | ✅     | `maxAttemptLimit = 100`           |
| Event list limit bounded to 100 | ✅     | `maxEventListLimit = 100`         |
| Response body drain bounded     | ✅     | `io.LimitReader(resp.Body, 4096)` |

## Webhook Signing

| Check                                   | Status | Evidence                              |
| --------------------------------------- | ------ | ------------------------------------- |
| HMAC-SHA256 signing                     | ✅     | `internal/security/signature.go`      |
| Constant-time verification              | ✅     | `hmac.Equal`                          |
| Tampered body and wrong secret rejected | ✅     | Signature tests                       |
| Stale timestamp rejected                | ✅     | `VerifyWithFreshness`                 |
| Signing secret never logged or returned | ✅     | Logging and JSON serialization checks |

## Graceful Shutdown

| Check                                    | Status | Evidence                                      |
| ---------------------------------------- | ------ | --------------------------------------------- |
| HTTP server shuts down on SIGTERM        | ✅     | `cmd/relay/main.go`, 10-second timeout        |
| Worker waits for in-flight goroutines    | ✅     | `Worker.Run` uses `sync.WaitGroup`            |
| Worker stops on context cancellation     | ✅     | `TestWorkerIntegrationRunStopsOnCancellation` |
| Whole-process SIGTERM behavior exercised | ✅     | Real-process shutdown tests, PR #238          |
| Interrupted attempt accounting handled   | ✅     | PR #241                                       |

Whole-process shutdown under load is covered by real-process SIGTERM tests (#238). These tests are platform-dependent, skip on Windows, and require `MONGODB_TEST_URI`.

On shutdown, in-flight attempts are cancelled. Where the outcome can be determined, the attempt is recorded and the delivery is returned to pending with a retry scheduled (#241). If the outcome cannot be determined, lease expiry allows another worker to reclaim the delivery. This preserves at-least-once semantics. Downstream consumers should therefore be idempotent.

## MongoDB Outage

| Check                                    | Status | Evidence                             |
| ---------------------------------------- | ------ | ------------------------------------ |
| Startup fails fast on empty URI          | ✅     | `internal/database/mongo.go`         |
| Startup ping has a 5-second timeout      | ✅     | Mongo client configuration           |
| Startup ping cleans up client on error   | ✅     | `client.Disconnect`                  |
| Handlers return 503 on storage errors    | ✅     | Handler integration tests            |
| Internal errors are not leaked           | ✅     | Inspection handler tests             |
| Handler recovers after outage            | ✅     | `TestHandlerRecoversFromMongoOutage` |
| Worker survives and resumes after outage | ✅     | `TestWorkerRecoversFromMongoOutage`  |
| Delivery state preserved                 | ✅     | Worker outage integration tests      |

## Health Endpoints

| Check                                   | Status | Evidence                                      |
| --------------------------------------- | ------ | --------------------------------------------- |
| `/healthz` returns 200                  | ✅     | `TestLivenessReturnsOK`                       |
| `/healthz` independent of MongoDB       | ✅     | `TestLivenessDoesNotDependOnMongo`            |
| `/readyz` reflects MongoDB availability | ✅     | Readiness integration tests                   |
| Both endpoints reject non-GET requests  | ✅     | Health handler tests                          |
| Responses do not leak internal details  | ✅     | `TestHealthResponsesDoNotLeakInternalDetails` |

## Confirmed Limitations

These are known constraints, not necessarily defects. Operators should account for them during deployment and capacity planning.

### Per-endpoint rate limits are per-process by default

Endpoints support an optional `rate_limit_rps` field. By default, the token bucket is in-memory and local to each Relay process. Deploying `N` replicas can allow an aggregate outbound rate of up to `N × rate_limit_rps` per endpoint.

Set `RELAY_CLUSTER_RATE_LIMIT=true` to coordinate the bucket across instances through MongoDB's `rate_limits` collection.

### Cluster rate limiting is fail-open

If MongoDB is unavailable, the Mongo-backed limiter falls back to a process-local limiter and logs a warning. The aggregate rate can temporarily exceed the configured limit until MongoDB recovers. This is intentional because rate limiting is a fairness mechanism, not a security boundary.

### No automatic replay of terminal failures

Deliveries that exhaust `max_attempts` reach `failed` and remain there. Recovery requires an operator to call `POST /v1/events/{id}/replay` after the downstream service recovers.

### No cross-region MongoDB failover

Relay relies on the configured MongoDB replica-set topology. Geo-redundant deployments require MongoDB-level architecture and configuration.

### No endpoint-specific HTTP status-class metrics

Metrics distinguish delivery outcomes but do not provide a complete breakdown by downstream HTTP status class. Detailed status codes are available in delivery attempts and structured logs.

### Health endpoints are unauthenticated

`/healthz` and `/readyz` are public by design for orchestrator probes and load balancers. Responses contain only service health and database status.

## Rate Limit Coordination

Per-endpoint `rate_limit_rps` is process-local by default. Set `RELAY_CLUSTER_RATE_LIMIT=true` to coordinate limits across Relay instances through MongoDB's `rate_limits` collection.

| Check                                         | Status | Evidence                                                             |
| --------------------------------------------- | ------ | -------------------------------------------------------------------- |
| Two instances share one token bucket          | ✅     | `TestWorkerIntegrationClusterRateLimitSharedAcrossInstances`         |
| Aggregate rate bounded by configured rate     | ✅     | Same integration test                                                |
| Deferred deliveries do not consume an attempt | ✅     | `TestWorkerIntegrationClusterRateLimitDeferredDoesNotConsumeAttempt` |
| MongoDB error falls back to local limiter     | ✅     | `TestMongoRateLimiterFallsBackToLocalOnMongoError`                   |
| Local default behavior unchanged              | ✅     | Existing local limiter integration test                              |

### Schema and atomicity

The `rate_limits` collection stores one document per endpoint, including token balance, capacity, configured rate and refill timestamps. The collection is created on first use. Refill and decrement happen in one atomic `findOneAndUpdate` using an aggregation pipeline. MongoDB 5.0 or later is required.

Burst capacity equals the configured requests-per-second value. Long-run throughput is bounded by the configured aggregate rate while the Mongo-backed limiter is available.

### Failure behavior

When MongoDB is unavailable, the limiter falls back to a process-local token bucket and logs a warning. Delivery continues, but the aggregate rate may temporarily exceed the configured limit. Monitor `rate limiter mongo error` log entries.

## Operational Procedures

### MongoDB outage

**Detection:** `/readyz` returns 503; `relay_worker_processing_errors_total` increases; handler logs report query failures.

**Behavior:** Handlers return 503. The worker continues polling. Deliveries whose state cannot be confirmed are recovered through lease expiry. Polling resumes when MongoDB is reachable.

**Recovery:**

1. Restore MongoDB availability.
2. Confirm `/readyz` returns 200.
3. Confirm worker processing errors stop increasing.
4. Verify deliveries resume through `/v1/events/{id}/deliveries`.

### Worker stalled

**Detection:** `time() - relay_worker_last_processed_timestamp_seconds > 60` or `relay_deliveries_oldest_pending_seconds` continues to grow.

**Recovery:**

1. Inspect logs for panics or repeated errors.
2. Verify MongoDB reachability.
3. Restart the process if the worker loop is stuck.
4. Verify pending deliveries are reclaimed and processed.

### Delivery backlog growth

**Detection:** `relay_deliveries_oldest_pending_seconds` exceeds the operational threshold or `relay_worker_in_flight_deliveries` remains at the concurrency cap.

**Recovery:**

1. Identify slow endpoints using `relay_deliveries_per_endpoint` and delivery-attempt records.
2. Investigate downstream latency and retry volume.
3. Increase `RELAY_WORKER_CONCURRENCY` only after checking host and MongoDB capacity.
4. Add Relay instances only after considering cluster rate-limit configuration and database contention.

### Manual replay after recovery

Terminal failures do not automatically recover. After confirming that a downstream service is healthy:

```bash
curl -X POST "http://relay:8080/v1/events/${EVENT_ID}/replay" \
  -H "Authorization: Bearer ${RELAY_API_KEY}"
```

Replay resets the event's deliveries to pending with `attempts = 0`. The worker picks them up on a subsequent poll.

## Benchmark Evidence

See [`docs/benchmarks/mongo-contention.md`](benchmarks/mongo-contention.md). This is a local standalone-server benchmark, not a production capacity guarantee.

In a 30-second mixed run at 400 offered events per second with 1,600 seeded pending deliveries, ingestion remained near 400/s while delivery throughput declined. One run measured 134.70 deliveries/s overall and ended with 9,559 queued deliveries. From an empty queue at the same offered rate, delivery measured 399.87/s. These observations show that backlog depth and accumulated database history materially affect the tested workload. They do not establish a universal capacity limit.

## Release Checklist

Before cutting a release:

- [ ] `go build ./...` passes.
- [ ] `go vet ./...` passes.
- [ ] `go test -count=1 ./...` passes.
- [ ] MongoDB integration tests pass against a fresh test instance.
- [ ] Outage integration tests pass.
- [ ] `git diff --check` reports no whitespace issues.
- [ ] `.env.example` reflects every environment variable read by `internal/config`.
- [ ] Docker Compose forwards supported environment variables.
- [ ] `README.md` describes new configuration and behavior.
- [ ] `docs/observability.md` reflects the current metric set.
- [ ] Release notes describe behavioral changes.
