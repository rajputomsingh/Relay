# Delivery Benchmarks

Reproducible benchmarks for Relay's delivery pipeline. The harness exercises the real `delivery.Worker` and production MongoDB schema rather than a separate delivery implementation.

## Prerequisites

- Go version supported by the repository's `go.mod`.
- A reachable MongoDB instance.
- Docker, if using the local MongoDB setup below.
- A shell that can run `go run`.

The harness reads `MONGODB_TEST_URI` by default. Override it with `--mongo-uri`.

## Quick Start

### 1. Start MongoDB

Run in PowerShell:

```powershell
docker run -d --name relay-mongo -p 27017:27017 mongo:7
```

### 2. Configure the connection string

```powershell
$env:MONGODB_TEST_URI = "mongodb://localhost:27017"
```

### 3. Run a benchmark

```powershell
go run ./bench --concurrency 4 --behavior fast --count 500
```

Raw JSON results are written to `bench/results/` by default.

> Benchmark runs create temporary database state. Use a dedicated test MongoDB instance, never a production database.

## Configuration Flags

| Flag                   | Default            | Description                                                                                  |
| ---------------------- | ------------------ | -------------------------------------------------------------------------------------------- |
| `--concurrency`        | `4`                | Delivery worker concurrency. Supported range: 1 to 128.                                      |
| `--behavior`           | `fast`             | Downstream behavior to simulate.                                                             |
| `--count`              | `500`              | Number of deliveries seeded before measurement.                                              |
| `--max-attempts`       | `8`                | Maximum delivery retry attempts. Supported range: 1 to 20.                                   |
| `--drain-timeout`      | `5m`               | Maximum time to wait for the backlog to drain.                                               |
| `--mongo-uri`          | `MONGODB_TEST_URI` | MongoDB connection string. Defaults to the environment variable.                             |
| `--database`           | Generated          | Database name. A unique name is selected when unset.                                         |
| `--output`             | `bench/results`    | Directory for raw JSON results.                                                              |
| `--slow-delay`         | `100ms`            | Artificial delay for the `slow` behavior.                                                    |
| `--transient-failures` | `50`               | Initial failures before `transient-503` recovers.                                            |
| `--outage-duration`    | `30s`              | Duration of the simulated `outage` behavior.                                                 |
| `--warmup`             | `50`               | Deliveries processed before measurement. Warm-up results are excluded.                       |
| `--quiet`              | `false`            | Suppresses periodic progress output.                                                         |
| `--matrix`             | `false`            | Runs the supported behavior matrix.                                                          |
| `--concurrency-levels` | `1,4,8,16`         | Comma-separated concurrency levels for matrix runs.                                          |
| `--worker-instances`   | `1`                | Number of `delivery.Worker` instances sharing the queue.                                     |
| `--rate-limit-rps`     | `0`                | Per-endpoint `rate_limit_rps` applied to the seeded endpoint. Zero disables rate limiting.   |
| `--cluster-rate-limit` | `false`            | Enables MongoDB-backed cluster rate limiting. Requires `--rate-limit-rps` greater than zero. |

## Downstream Behaviors

| Behavior        | Simulated response                                | Purpose                                                    |
| --------------- | ------------------------------------------------- | ---------------------------------------------------------- |
| `fast`          | HTTP 204                                          | Measure practical throughput with a fast receiver.         |
| `slow`          | HTTP 204 after a controlled delay                 | Evaluate concurrency under I/O latency.                    |
| `http-500`      | HTTP 500                                          | Measure retry overhead and failure-path database activity. |
| `timeout`       | No response until the client cancels              | Evaluate cancellation and lease behavior.                  |
| `transient-503` | HTTP 503 for the first N requests, then HTTP 204  | Measure recovery and backlog drainage.                     |
| `outage`        | HTTP 503 for a configured duration, then recovery | Measure behavior during a temporary downstream outage.     |
| `unavailable`   | Connection refused                                | Evaluate fast-failure behavior and database pressure.      |

## Running the Concurrency Matrix

```powershell
go run ./bench --matrix --count 500 --concurrency-levels 1,4,8,16
```

To evaluate a specific behavior:

```powershell
go run ./bench --matrix --behavior http-500 --concurrency-levels 1,2,4
```

The harness writes a consolidated summary to `bench/results/summary.md` and raw JSON results for individual runs.

## Comparing Worker Instances and Rate Limiting

`--worker-instances` starts multiple worker instances against the same benchmark queue. `--rate-limit-rps` applies a per-endpoint limit to the seeded endpoint. With `--cluster-rate-limit`, workers coordinate that limit through MongoDB instead of relying on independent process-local buckets.

One worker instance with a 50 requests-per-second endpoint limit:

```powershell
go run ./bench --count 500 --worker-instances 1 --rate-limit-rps 50
```

Three worker instances with a shared MongoDB-backed limit:

```powershell
go run ./bench --count 500 --worker-instances 3 --rate-limit-rps 50 --cluster-rate-limit
```

Keep count, concurrency, downstream behavior, MongoDB version and host resources constant when comparing runs. Compare delivered throughput, attempt rate, latency, backlog and failures. Cluster rate limiting is opt-in.

## Measurements

### Throughput

- **Successful throughput:** Deliveries reaching the `delivered` terminal state per second.
- **Attempted request rate:** HTTP delivery requests attempted per second.

These metrics are reported separately so retries and failed requests do not inflate successful throughput.

### Latency

- **HTTP handler latency:** Time spent inside the mock downstream server's request handler. This is not client-observed network round-trip time.
- **Attempt duration:** `delivery_attempts.duration_ms` recorded in MongoDB.
- **Queue latency to first attempt:** Earliest attempt's `started_at` minus delivery `created_at`.
- **Queue latency to delivery:** Delivery `delivered_at` minus delivery `created_at`.

### Drain Time and Backlog

Drain time is the wall-clock time from worker startup until the seeded workload reaches its terminal state. Pending and processing delivery counts are sampled during the run.

### Failure Rate

The proportion of failed deliveries among completed deliveries. Reports should include the numerator and denominator.

## Result Files

A typical result directory looks like this:

```text
bench/results/
├── .gitkeep
├── 4_fast_<timestamp>.json
├── 4_slow_<timestamp>.json
└── summary.md
```

Exact filenames depend on the harness implementation. Raw JSON files preserve per-run measurements. The consolidated Markdown report supports comparisons across concurrency levels and downstream behaviors.

## Database Isolation and Cleanup

Each run is intended to use a unique database name:

```text
relay_bench_<unix_nano>
```

The harness should drop the temporary database after successfully persisting results.

If a run is interrupted, identify its database name and remove only that benchmark database. For a local MongoDB container:

```powershell
docker exec relay-mongo mongosh --eval "db.getSiblingDB('<dbname>').dropDatabase()"
```

Verify the database name before dropping it. Never run cleanup commands against a production database.

## Reproducibility

Record the following for every benchmark run:

- Git commit SHA.
- Go version and operating system.
- MongoDB version.
- Worker concurrency and worker instance count.
- Rate-limit settings, including whether cluster rate limiting is enabled.
- Downstream behavior and parameters.
- Seeded delivery count, warm-up count and drain timeout.
- Successful and failed delivery counts.
- Latency percentiles and throughput metrics.
- Any database metrics collected or unavailable.

For meaningful comparisons:

1. Keep workload and environment consistent.
2. Keep retry and timeout settings fixed.
3. Run warm-up before collecting measurements.
4. Repeat each scenario where practical.
5. Compare throughput alongside latency, failure rate and backlog drainage.
6. Record errors and incomplete runs rather than silently excluding them.

## Interpreting Results

Higher concurrency does not necessarily mean higher throughput. Downstream latency, retry behavior, database contention and worker overhead can all affect results.

Interpret throughput together with p95/p99 latency, failure rates and backlog drainage. A faster run that increases failures or produces substantially worse tail latency may not represent an operational improvement.

## Repository and Reporting Policy

- Commit the benchmark harness and its documentation.
- Keep exploratory JSON output local unless needed for reproducibility or review.
- Include representative raw results and a reviewed aggregate report when publishing verified findings.
- Store the reviewed MongoDB contention report in `docs/benchmarks/mongo-contention.md`.

Do not publish benchmark numbers as verified until the harness has run successfully and the reported metrics have been checked against actual output.
