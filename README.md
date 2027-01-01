<p align="center">
  <img src="https://github.com/user-attachments/assets/099d8010-9f89-4536-b7b1-392d1667be3c" width="110" height="110" alt="Relay logo" />
</p>

<p align="center">
  <strong>Reliable webhook delivery infrastructure, built in Go.</strong>
  <br />
  <sub>Event ingestion · Concurrent delivery · Automatic retries · Failure recovery · Observability</sub>
</p>

<p align="center">
  <img width="1501" height="292" alt="techStack" src="assets/techStackdock.png" />
</p>

## What is Relay?

Relay is a self-hosted webhook delivery service written in Go, with MongoDB as its persistence layer. It accepts events over HTTP and delivers them asynchronously to registered endpoints.

Webhook delivery becomes difficult when receiving services go offline, requests time out, or workers stop unexpectedly. Applications often end up implementing their own retry logic, queues, and delivery tracking. Relay handles these parts separately so the application sending an event does not have to manage every delivery attempt.

## Features

Relay provides the core infrastructure for reliable asynchronous webhook delivery:

- **Event ingestion & idempotency** - Accept events over HTTP and prevent duplicate event creation.
- **Concurrent delivery workers** - Process deliveries asynchronously across registered endpoints.
- **Automatic retries** - Recover from transient failures using exponential backoff and jitter.
- **Lease-based recovery** - Use expiring leases and fencing to recover abandoned work and prevent stale workers from overwriting newer state.
- **Delivery tracking & replay** - Inspect delivery outcomes and replay failed events.
- **HMAC-SHA256 signing** - Sign outgoing webhook requests for receiver-side verification.

### Developer Experience & Observability

- **Prometheus metrics** and Grafana dashboards for operational visibility.
- **Docker support** for deployment.
- **SDKs** for Go, Node.js, and Python.
- **`relay-cli`** for event submission, endpoint management, and local development.

## Architecture

<p align="center">
  <img width="1384" height="796" alt="Relay system architecture" src="assets/architecture.png" />
</p>

Relay separates event ingestion from asynchronous delivery. When an application submits an event, the API validates the request, checks its idempotency key, and persists the event in MongoDB alongside delivery records for matching endpoints.

Background workers claim pending deliveries using leases and send HTTP requests to the registered endpoints. Each delivery attempt and its outcome are recorded, while unsuccessful deliveries are scheduled for retry when appropriate. If a worker crashes before completing a delivery, its lease eventually expires, allowing another worker to reclaim the work.

## Getting Started

You'll need Go, MongoDB 7 or a compatible deployment, and optionally Docker with Docker Compose.

Clone the repository and move into the project directory:

```bash
git clone https://github.com/rajputomsingh/relay.git
cd relay
```

Create your environment file:

```bash
cp .env.example .env
```

Configure MongoDB and the API credentials:

```env
APP_ENV=development
PORT=8080
MONGODB_URI=mongodb://localhost:27017
MONGODB_DATABASE=relay

# Legacy tenant API authentication
RELAY_API_KEY=your-tenant-api-key
RELAY_LEGACY_TENANT_ID=your-legacy-tenant-id

# Operator-only authentication for GET /metrics
RELAY_METRICS_API_KEY=your-separate-operator-metrics-key
```

Relay separates tenant API authentication from operator-only metrics authentication. Tenant API routes accept either the configured legacy API key or a MongoDB-backed tenant API key. The legacy `RELAY_API_KEY` is associated with `RELAY_LEGACY_TENANT_ID`. The `/metrics` endpoint uses the separate `RELAY_METRICS_API_KEY` credential.

Both API keys must contain at least 32 characters. Do not reuse the tenant API key for Prometheus or expose the operator metrics key to application clients. See the [deployment guide](docs/deployment.md) for production configuration and secret rotation.

Start Relay using Docker Compose:

```bash
make docker-up
```

Alternatively, run it directly:

```bash
go mod download
go run ./cmd/relay
```

Once the server is running, check its health and database connection:

```bash
curl http://localhost:8080/healthz
curl http://localhost:8080/readyz
curl http://localhost:8080/v1/health
```

If the containers fail to start or Relay cannot reach MongoDB, see the [Docker Compose troubleshooting guide](docs/deployment.md#troubleshooting).

## relay-cli

The fastest way to test webhooks locally. Download the binary for your platform from the [latest release](https://github.com/rajputomsingh/relay/releases/latest), then:

```bash
relay-cli login --api-key <your-key>
relay-cli endpoints list
relay-cli events send --source my-app --type user.created --data '{"user_id":"u_1"}'
```

Forward events to a local receiver, the same way `stripe listen` works:

```bash
relay-cli listen --forward-to http://localhost:3000/webhook --secret whsec_...
```

Each forwarded request includes `X-Relay-Event-ID`, `X-Relay-Timestamp`, and `X-Relay-Signature` (HMAC-SHA256).

| Command                                         | Purpose                                     |
| ----------------------------------------------- | ------------------------------------------- |
| `relay-cli login`                               | Save your API key to `~/.relay/config.json` |
| `relay-cli endpoints create/list/update/delete` | Manage endpoints                            |
| `relay-cli events send/list/replay`             | Send, inspect, and replay events            |
| `relay-cli listen`                              | Forward signed events to a local receiver   |

Available for Linux (amd64/arm64), macOS (Intel/Apple Silicon), and Windows (amd64). Each binary is published with SHA256 checksums. See [docs/cli.md](docs/cli.md) for full usage and shell completion setup.

## Sending Events

Relay exposes an HTTP API for submitting events. Requests to `/v1/*` endpoints require Bearer token authentication.

```bash
curl -X POST http://localhost:8080/v1/events \
  -H "Authorization: Bearer YOUR_RELAY_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Idempotency-Key: user-created-001" \
  -d '{
    "source": "my-app",
    "event_type": "user.created",
    "data": {
      "userId": 123
    }
  }'
```

The idempotency key identifies the submission and prevents the same event from being ingested repeatedly.

### Python (requests)

You can submit events directly through Relay's HTTP API without installing the Python SDK.

Install the dependency:

```bash
pip install requests
```

Submit an event:

```python
import requests

RELAY_URL = "http://localhost:8080"
API_KEY = "YOUR_RELAY_API_KEY"

payload = {
    "source": "my-app",
    "event_type": "user.created",
    "data": {"userId": 123},
}

headers = {
    "Authorization": f"Bearer {API_KEY}",
    "Idempotency-Key": "user-created-001",
}

try:
    response = requests.post(
        f"{RELAY_URL}/v1/events",
        json=payload,
        headers=headers,
        timeout=10,
    )
    response.raise_for_status()
    print("Relay response:", response.json())
except requests.exceptions.HTTPError as exc:
    print(f"Relay returned HTTP {exc.response.status_code}: {exc.response.text}")
except requests.exceptions.Timeout:
    print("The request timed out. Retry using the same Idempotency-Key.")
except requests.exceptions.ConnectionError:
    print("Could not connect to Relay. Check that the server is running.")
except requests.exceptions.RequestException as exc:
    print(f"Request failed: {exc}")
```

A newly accepted event returns **HTTP 202** with a JSON body containing `status: "accepted"`, `event_id`, and `idempotency_key`. Repeating a submission with the same idempotency key returns **HTTP 200** with `status: "already_accepted"`, preventing duplicate ingestion.

Client errors (4xx) generally indicate a request or authentication problem; server errors (5xx) indicate that Relay could not complete processing. If a request times out or the connection drops, retry with the **same** idempotency key so the event is not ingested twice.

## SDKs

Relay has official SDKs for Go, Node.js/TypeScript, and Python. Each client provides an interface for submitting events without having to construct HTTP requests manually.

### Go

```bash
go get github.com/rajputomsingh/relay-go
```

```go
client := relay.NewClient("your-api-key")

resp, err := client.SendEvent(
    context.Background(),
    relay.Event{
        Source:    "my-app",
        EventType: "user.created",
        Data:      map[string]interface{}{"userId": 123},
    },
    "user-created-001",
)
```

### Node.js / TypeScript

```bash
npm install @rajputomsingh/relay-node
```

```typescript
import { Relay } from "@rajputomsingh/relay-node";

const relay = new Relay({
  apiKey: process.env.RELAY_API_KEY!,
});

await relay.sendEvent(
  {
    source: "my-app",
    event_type: "user.created",
    data: { userId: 123 },
  },
  "user-created-001",
);
```

### Python

```bash
pip install relay-python-sdk
```

```python
from relay_python import Relay

client = Relay(
    api_key="your-api-key",
    base_url="http://localhost:8080",
)

client.send_event(
    source="my-app",
    event_type="user.created",
    data={"userId": 123},
    idempotency_key="user-created-001",
)
```

## Delivery and Retries

Relay uses at-least-once delivery semantics. A delivery can be attempted more than once, so receiving applications should handle duplicate events using a stable event identifier.

HTTP 2xx responses are treated as successful deliveries. HTTP 408, 429, and 5xx responses, along with network and connection errors, are eligible for retry. Other HTTP 4xx responses are treated as terminal failures.

Retry delays use exponential backoff with jitter and are limited by the configured maximum number of attempts. Deliveries that reach the attempt limit can be replayed through the API.

Workers use lease tokens to coordinate ownership of deliveries. Expired leases allow unfinished work to be reclaimed, while lease fencing prevents an outdated worker from overwriting a newer result.

## API Reference

The API covers event submission, endpoint management, delivery inspection, and event replay. Health and monitoring endpoints are also available.

Interactive API documentation is available through Swagger UI when Relay is running:

```text
http://localhost:8080/swagger/index.html
```

The API specification is maintained in the repository.

## Security

Relay supports HMAC-SHA256 signatures for outgoing webhook requests. When an endpoint has a signing secret configured, Relay signs the original request body and includes the signature in the `X-Relay-Signature` header. The HMAC signature is computed over the timestamp value from `X-Relay-Timestamp` and the original request body.

Receivers should verify requests with the SDK helpers, which check the signature and reject timestamps outside a freshness window:

| SDK                                                           | Helper                         | Freshness window                        |
| ------------------------------------------------------------- | ------------------------------ | --------------------------------------- |
| [Go](sdk-go/README.md#webhook-signatures)                     | `relay.VerifyWebhookSignature` | Required argument; pass `5*time.Minute` |
| [Node.js](sdk-node/README.md#webhook-signatures)              | `verifyWebhookSignature`       | Five minutes by default                 |
| [Python](sdk-python/README.md#webhook-signature-verification) | `verify_webhook_signature`     | Five minutes by default                 |

To verify requests without an SDK, follow the [webhook signing protocol](docs/webhook-signing.md).

Receiving applications should verify signatures against the raw request body using constant-time comparison. API keys and signing secrets should be kept out of source control, and production deployments should use HTTPS.

## Monitoring

Relay exposes Prometheus metrics through its authenticated `/metrics` endpoint and includes a Grafana dashboard for monitoring delivery activity.

The monitoring stack can be started separately:

```bash
docker compose -f docker-compose.monitoring.yml up -d
```

Health checks, delivery attempt history, graceful shutdown, and lease recovery are also included.

### Delivery tracing

[Opt-in OpenTelemetry tracing](docs/tracing.md) follows an event across MongoDB, worker attempts and retries. Replays and repairs link back to the original event. The guide includes collector setup and a concurrent benchmark.

### Service health

`GET /v1/health` reports the health of the Relay service itself and needs no authentication, so load balancers, orchestrators, and uptime monitors can poll it:

```json
{
  "status": "ok",
  "mongo": "ok",
  "worker": "ok",
  "version": "dev",
  "uptime_seconds": 3612
}
```

| Field            | Values                    | Meaning                                                                                                                                                   |
| ---------------- | ------------------------- | --------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `status`         | `ok`, `degraded`, `down`  | `down` when MongoDB is unreachable, `degraded` when the worker is not `ok`, otherwise `ok`                                                                |
| `mongo`          | `ok`, `unreachable`       | MongoDB answered a ping within 2 seconds                                                                                                                  |
| `worker`         | `ok`, `stale`, `disabled` | `stale` when the delivery worker has not polled for more than three poll intervals, `disabled` when it never started; omitted when MongoDB is unreachable |
| `version`        | string                    | Build version, `dev` unless set with `-ldflags "-X main.version=<version>"`                                                                               |
| `uptime_seconds` | integer                   | Seconds since the process started                                                                                                                         |

The endpoint returns `200` for `ok` and `degraded`, and `503` for `down`. An idle worker that finds nothing to deliver still reports `ok`, because worker health comes from its last poll rather than its last delivery. For per-destination health, use `GET /v1/endpoints/{id}/health`.

## Benchmarks

The repository includes a benchmark harness for testing delivery throughput, worker concurrency, failure scenarios, and recovery.

One recorded local run processed 5,000 deliveries using up to 32 workers, with a reported peak throughput of 43.5 deliveries per second. The highest-concurrency run completed in 115 seconds.

These results were recorded on a single Windows development machine running Go 1.27.0 and MongoDB 7 in Docker. They are specific to that environment.

The benchmark methodology and results are available in [docs/benchmarks.md](docs/benchmarks.md).

## Development

Install dependencies:

```bash
go mod download
```

Run the application:

```bash
go run ./cmd/relay
```

Run the unit tests:

```bash
go test ./internal/config ./internal/security ./internal/handlers -count=1
```

Integration tests require MongoDB and the `MONGODB_TEST_URI` environment variable:

```bash
export MONGODB_TEST_URI="mongodb://localhost:27017"
go test ./internal/delivery -count=1
```

Before submitting changes, run the complete validation suite:

```bash
go test ./...
go vet ./...
go build ./...
git diff --check
```

## Multi-Tenant Architecture

Relay implements tenant isolation across its API authentication, persistence, and delivery lifecycle.

### Tenant identity and authentication

Tenant identity is resolved from trusted API credentials and propagated through request handling and tenant-scoped data access.

Relay supports two authentication paths:

- **MongoDB-backed API keys** - `MongoResolver` looks up the SHA-256 hash of a presented key in the `api_keys` collection and validates its tenant mapping, expiration, and revocation state.
- **Legacy API-key compatibility** - `LegacyResolver` continues to support existing installations by mapping `RELAY_API_KEY` to `RELAY_LEGACY_TENANT_ID`.

The application composes these with `ChainResolver`, trying the legacy resolver and then the MongoDB-backed resolver. The operator-only `/metrics` route remains outside tenant middleware and uses `RELAY_METRICS_API_KEY`.

### Tenant-scoped processing

Tenant context is carried through request handling, repository operations, delivery processing, retries, replay, and recovery. Tenant-aware repository queries enforce data isolation at the persistence boundary.

### Legacy data migration

The `relay-admin migrate-tenant` commands support controlled migration of legacy records:

- `plan` - Inspect ownership and identify migration blockers without modifying data.
- `apply` - Backfill eligible records for an explicitly selected tenant.
- `verify` - Check tenant ownership across the relevant collections.

See the [tenant migration guide](docs/tenant-migration.md) for preflight requirements, backup and maintenance guidance, migration commands, verification, and recovery considerations.

**Migration safety matters:** the migration is intended for records whose ownership is known. Back up the database, stop all writers, confirm the ownership policy, and verify the result before resuming traffic. The migration tool does not infer tenant ownership.

## Current Limitations

The multi-tenant implementation is present on `main`, including the live MongoDB-backed authentication chain and legacy migration tooling. However, implementation completion is not the same as release validation.

Relay v1.5.0 is tracking additional production-readiness work, including concurrent tenant-isolation testing, multi-instance delivery coordination, security regression coverage, failure-recovery validation, and reproducible performance benchmarks. See [issue #213](https://github.com/rajputomsingh/Relay/issues/213).

There is currently no dedicated web dashboard for managing events and endpoints. Metrics collection queries MongoDB during Prometheus scrapes, and full network-level end-to-end testing remains an area for further work.

## Roadmap

### Delivered

- [x] Go HTTP server and MongoDB persistence
- [x] Event ingestion with idempotency
- [x] Asynchronous delivery workers
- [x] Automatic retries and lease recovery
- [x] Delivery history and event replay
- [x] HMAC-SHA256 webhook signing
- [x] Docker and Docker Compose
- [x] Prometheus metrics and Grafana dashboards
- [x] OpenAPI and Swagger documentation
- [x] CI/CD pipeline with `golangci-lint`
- [x] Official Go, Node.js, and Python SDKs
- [x] `relay-cli` with signed `listen` forwarding (v1.4.0)
- [x] Timestamped HMAC signing (`X-Relay-Timestamp`) with receiver-side freshness verification
- [x] Automated SDK release workflows (#179)
- [x] Multi-tenant schema and tenant ownership foundations
- [x] Tenant identity resolution and context propagation
- [x] Tenant-scoped repository isolation
- [x] Tenant-aware delivery workers, retries, replay, and recovery
- [x] MongoDB-backed API-key authentication through `ChainResolver`
- [x] Legacy record migration tooling (`relay-admin migrate-tenant`)

### In Progress

- [ ] v1.5.0 production-readiness validation - concurrent tenant workloads, security regression coverage, multi-instance delivery coordination, failure recovery, and reproducible benchmarks ([#213](https://github.com/rajputomsingh/Relay/issues/213))

### Planned

- [ ] Web dashboard for event inspection and replay

## Contributing

Relay is open source, and contributions are welcome. If you're interested in Go, backend infrastructure, distributed systems, or webhook delivery, take a look at the open issues.

For substantial changes, please open an issue first so the proposed approach can be discussed before implementation. Bug fixes, tests, documentation improvements, and focused pull requests are welcome.

[Issues](https://github.com/rajputomsingh/relay/issues) · [Good First Issues](https://github.com/rajputomsingh/relay/labels/good%20first%20issue) · [Contributing Guidelines](CONTRIBUTING.md)

## Contributors

Relay is built with contributions from the community.

<!-- contributors:start -->
<p align="center">
  <a href="https://github.com/rajputomsingh/Relay/graphs/contributors">
    <img src="https://contrib.rocks/image?repo=rajputomsingh/Relay" alt="Relay contributors" />
  </a>
  <br />
  <sub>
    View the
    <a href="https://github.com/rajputomsingh/relay/graphs/contributors">GitHub contributors graph</a>
    or the
    <a href="CONTRIBUTORS.md">project contributor list</a>.
  </sub>
</p>
<!-- contributors:end -->

## License

Relay is licensed under the Apache License 2.0. See [LICENSE](LICENSE) for details.

---

<p align="center">
  <strong>Relay</strong>
  <br />
  Built with Go.
</p>
