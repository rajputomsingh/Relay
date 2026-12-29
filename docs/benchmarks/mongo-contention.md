# MongoDB contention during ingestion and delivery

[Issue #77](https://github.com/rajputomsingh/Relay/issues/77) asks how
ingestion and delivery interact on one MongoDB client. At 400 offered
events/s with 1,600 pending rows, mixing the paths reduced delivery from
398.50 to 299.00/s. The p95 claim command rose from 7.28 to 24.31 ms.
Pool checkout p95 was under 1 µs in both cases. Starting mixed with an empty
queue instead yielded 399.00 deliveries/s. Queue depth materially changed
the result.

## Measured results

Each cell is the median of three trial values, including the individual
nearest-rank percentiles. The first column applies to **each** active path.
For example, 400 mixed means 400 scheduled POSTs/s and a nominal 400
delivery polls/s. I and D denote ingestion and delivery. The initial backlog
is 320, 1,600 or 4,800 for the three rates. “Pool 4”, “1 worker” and
“empty start” change one mixed setting from max pool 24, four workers and
the seeded backlog. End queue includes processing leases.

| Offered/s | Mode or mixed variant | I/s | I p50 / p95 / p99 ms | D/s | D p50 / p95 / p99 ms | End queue |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 80 | ingestion-only | 80.00 | 4.79 / 6.07 / 7.36 | — | — | 640 |
| 80 | delivery-only | — | — | 80.00 | 5.84 / 8.10 / 8.83 | 0 |
| 80 | mixed | 80.00 | 4.31 / 7.20 / 8.72 | 80.00 | 4.53 / 6.75 / 7.66 | 320 |
| 80 | pool 4 | 80.00 | 4.40 / 8.09 / 10.12 | 80.00 | 4.93 / 6.85 / 7.93 | 320 |
| 80 | 1 worker | 80.00 | 4.31 / 5.71 / 6.87 | 80.00 | 2.65 / 3.95 / 5.10 | 320 |
| 80 | empty start | 80.00 | 4.48 / 7.12 / 8.68 | 79.00 | 3.47 / 5.23 / 6.47 | 4 |
| 400 | ingestion-only | 399.75 | 2.61 / 3.18 / 3.76 | — | — | 3200 |
| 400 | delivery-only | — | — | 398.50 | 5.73 / 8.65 / 9.55 | 6 |
| 400 | mixed | 399.75 | 3.12 / 6.35 / 7.38 | 299.00 | 7.79 / 25.66 / 53.77 | 2004 |
| 400 | pool 4 | 399.25 | 6.93 / 10.65 / 13.64 | 302.00 | 7.16 / 15.90 / 25.39 | 1992 |
| 400 | 1 worker | 399.75 | 2.73 / 4.13 / 5.27 | 180.50 | 3.68 / 4.42 / 4.91 | 2478 |
| 400 | empty start | 399.75 | 3.04 / 3.97 / 4.40 | 399.00 | 2.17 / 2.68 / 3.13 | 4 |
| 1200 | ingestion-only | 1199.25 | 3.06 / 3.50 / 4.19 | — | — | 9600 |
| 1200 | delivery-only | — | — | 168.75 | 20.16 / 34.18 / 96.56 | 4125 |
| 1200 | mixed | 1199.00 | 3.42 / 6.35 / 9.03 | 93.50 | 29.66 / 81.05 / 230.28 | 9226 |
| 1200 | pool 4 | 935.00 | 32.54 / 37.65 / 40.58 | 89.75 | 19.45 / 30.64 / 67.97 | 8211 |
| 1200 | 1 worker | 1199.00 | 3.31 / 4.58 / 7.01 | 80.75 | 9.39 / 14.24 / 18.52 | 9277 |
| 1200 | empty start | 1198.75 | 4.50 / 6.53 / 8.28 | 446.75 | 3.92 / 13.33 / 43.19 | 3013 |

**Errors and cutoff.** All 54 trials had 0% observed errors and 0%
timeouts on both active paths. Across 97,647 admitted requests and 34,383
claim commands there were no worker processing errors, driver command
failures or checkout failures. Of 100,800 scheduled requests, 3,153 were
skipped (all at 1,200/s with pool 4) and 158 finished late. Of the claims,
44 returned empty. Two recorded HTTP attempts were canceled during
shutdown. The database contained three more delivered rows than the 34,279
in-window acknowledgements, one each in seeded mixed 400 trial 1 and
empty-start 1,200 trials 1 and 2. The throughput table excludes those three.

Seeded mixed delivery ranged across repeats from 298.75 to 304.50/s at 400
and from 93.25 to 94.00/s at 1,200. The 400/s mixed p95 from enqueue through
acknowledgement was 3,858 ms with the initial backlog and 12 ms from empty.
The much smaller service times in the table exclude time waiting in the queue.

### Pool and server observations

Pool % is time-weighted occupancy, peak is a connection count, checkout
p95 is in microseconds, and CPU % is relative to one core. Server counters
are totals per trial, including work while handlers settle.

| Offered/s | Mode or mixed variant | Pool % | Peak | Checkout p95 µs | Claim p95 ms | Docs examined | Write conflicts | CPU % | End MiB |
| ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 80 | ingestion-only | 1.4 | 3 | 3.08 | — | 1920 | 0 | 7 | 134 |
| 80 | delivery-only | 3.4 | 4 | 3.75 | 4.64 | 104320 | 991 | 31 | 141 |
| 80 | mixed | 3.6 | 5 | 2.54 | 3.88 | 156896 | 845 | 27 | 145 |
| 80 | pool 4 | 21.0 | 4 | 462.88 | 3.40 | 156843 | 720 | 25 | 127 |
| 80 | 1 worker | 2.9 | 2 | 2.33 | 1.09 | 208005 | 0 | 17 | 127 |
| 80 | empty start | 3.3 | 5 | 2.42 | 1.36 | 5478 | 474 | 17 | 125 |
| 400 | ingestion-only | 4.1 | 3 | 0.75 | — | 9600 | 0 | 24 | 176 |
| 400 | delivery-only | 12.5 | 4 | 0.88 | 7.28 | 2559964 | 4261 | 186 | 188 |
| 400 | mixed | 21.4 | 8 | 0.50 | 24.31 | 2818435 | 2923 | 296 | 210 |
| 400 | pool 4 | 98.0 | 4 | 827.21 | 12.96 | 2843948 | 1565 | 207 | 157 |
| 400 | 1 worker | 8.6 | 4 | 0.38 | 3.20 | 2937569 | 0 | 84 | 152 |
| 400 | empty start | 11.9 | 7 | 0.63 | 0.99 | 27282 | 3957 | 76 | 149 |
| 1200 | ingestion-only | 14.8 | 8 | 0.50 | — | 28800 | 0 | 89 | 254 |
| 1200 | delivery-only | 16.2 | 4 | 1.54 | 32.75 | 3248852 | 2219 | 316 | 271 |
| 1200 | mixed | 34.6 | 20 | 0.67 | 79.81 | 2639800 | 1163 | 438 | 312 |
| 1200 | pool 4 | 97.3 | 4 | 4683.38 | 16.84 | 2413799 | 53 | 145 | 185 |
| 1200 | 1 worker | 20.5 | 12 | 0.63 | 12.95 | 4531303 | 0 | 167 | 203 |
| 1200 | empty start | 37.7 | 19 | 0.92 | 11.56 | 3743530 | 1991 | 286 | 188 |

## What to try by offered rate

These are comparisons of the tested points, with one endpoint per event.
The rate bands do not locate capacity boundaries.

- **Below 100 events/s (80 tested).** One worker held 80 deliveries/s and
  reduced delivery p95 from 6.75 to 3.95 ms compared with four. Start with
  one worker for this fast endpoint and monitor backlog. Pool 4 also held
  80/s with four workers, though checkout p95 rose from 2.54 to 463 µs.
  There is no throughput evidence here for increasing the pool above four.
  These two changes were tested separately. The existing single-event
  queries and indexes kept pace. No batching or index change is justified
  at this point.
- **100–1,000 events/s (400 tested).** With 1,600 pending rows, four workers
  delivered 299/s versus 180.5/s with one. Pool 4 was 98% occupied and
  ingress p95 reached 10.65 ms versus 6.35 ms with pool 24. Prefer the
  larger tested pool for ingress latency under this load. Delivery still
  fell behind with either pool. At the same rate with an empty start,
  four workers and pool 24 delivered 399/s. Check backlog before tuning
  pool size. The seeded mixed run examined 2.82 million documents versus
  27 thousand from empty. Compare claim plans at both queue sizes before
  testing an index change. The per-event path kept up from empty, and
  these runs give no estimate of a batching benefit.
- **Above 1,000 events/s (1,200 tested).** Max pool 4 reached 97.3%
  occupancy. With all handler slots busy the generator skipped a median
  1,029 of 4,800 arrivals. Pool 24 admitted the full load and lifted
  successful ingress from 935 to 1,199/s. Use the larger tested pool when
  protecting ingress, while tracking queue growth. It still delivered only
  93.5/s with 4,800 initial rows. The narrower pool's lower delivery p95
  came with reduced admitted ingress, so the delivered latencies do not
  represent equal work.
  Four workers raised delivery from 80.75 to 93.50/s compared
  with one but also raised claim p95 from 12.95 to 79.81 ms. Even from
  empty, delivery reached only 446.75/s and left 3,013 rows. Treat this as
  overload. Investigate sorted claim cost and concurrent writes before
  adding workers. A larger pool alone has no demonstrated path to 1,200
  deliveries/s. Batching gains and alternative indexes remain unmeasured.

### Limits

The worker checks expired leases before claiming. Its claim matches pending
and expired processing rows, then sorts by `next_attempt_at` and `created_at`.
The existing `idx_delivery_due` and `idx_delivery_lease` start with status and
include a time field. The measurements do not reveal the winning plan or
prove that a missing sort key caused the slowdown. Compare execution stats
for the equivalent filter and sort on an isolated copy before proposing
a new index. No alternative indexes, query shapes or timed batches were
tested.

These short runs measure a single local standalone server with a fast
receiver, a small payload, no replication and no competing tenants. The
fixed order, scheduler jitter, cold connections, Docker virtualization and
monitor overhead can affect tails. Percentiles cover completions and miss
unfinished work. The seeded backlog grows with the offered rate, so use
within-rate comparisons. A sustained soak with representative queue age,
fan-out, retry traffic and downstream latency would be necessary for
production sizing.

## Reproduce

From the repository root, use the Go version in `go.mod` and a local Docker
Engine with a Unix socket. Have the official `mongo:7.0` image available
locally (`docker pull mongo:7.0` if needed). Check the digest when comparing
versions. The harness never pulls an image.

```sh
go test -race ./bench/mongo-contention
go run ./bench/mongo-contention -h
go run ./bench/mongo-contention -mode mixed -rate 400 -seconds 4 \
  -ingesters 32 -workers 4 -min-pool 0 -max-pool 24 -repeat 3
sh bench/mongo-contention/matrix.sh > /tmp/relay-contention.jsonl
```

[Full measured output](../../bench/mongo-contention/results.jsonl) contains
one JSON object per trial. The [matrix](../../bench/mongo-contention/matrix.sh)
runs the three modes in order, then three mixed variants, for each rate.
Allow about five minutes. To test an empty queue set `-backlog 0`. To isolate
rate from starting queue size use the same explicit `-backlog` for all rates.
A delivery-only run needs pending rows to do useful work.

Each invocation creates a uniquely named standalone container with a
Docker-assigned port bound to 127.0.0.1 and anonymous storage. It accepts no
MongoDB URI or database override and does not read Relay environment files.
Each trial uses a new client and a fresh database. Normal exit and handled
interrupts remove the container and volumes. After a hard kill check the
exact `relay-contention-...` name printed on stderr before removing only that
container with `docker rm -fv <name>`.

### Reference environment

- Relay base `9164941e5f34a0d642177af0fd569290bb6669bb` (see harness alongside this report),
  Go 1.27.0 darwin/arm64, MongoDB Go driver v2.11.0.
- Apple M3 Max, 48 GiB RAM, macOS 26.6.2. Docker Engine 29.9.3,
  10 virtual CPUs and 23.4 GiB VM memory. MongoDB 7.0.48, image
  `mongo@sha256:9896df581dfd0718b7abe112f4c37598d0986c54060e4ec1384997e6503c8c71`.
- Four seconds per trial, three repetitions, 32 concurrent handler slots,
  four worker goroutines, shared pool min 0 / max 24 unless indicated.
  Index creation and seeding run before the clock. No separate warm-up.
  Repeats share the running server within each invocation, so cache and
  connection ramp-up effects can differ. The harness runs trials serially.

### Workload

- One tenant, one enabled endpoint, one delivery per event. Seed data is a
  deterministic sequence of `seed-0` through `seed-(backlog-1)`, pending and
  due together. Live arrivals use distinct `live-<sequence>` keys. Both have
  source `bench`, type `bench.delivery` and a single numeric field `data.n`.
  Object IDs, timestamps, ports and goroutine scheduling vary. The default
  backlog equals rate × seconds in **all** modes, including ingestion-only.
  Seed inserts use batches of 500 outside the measurement window.
- [Ingestion](../../internal/handlers/events.go) calls the registered
  `POST /v1/events` handler in process with tenant context. It includes JSON
  processing, the event insert, [fan-out](../../internal/delivery/fanout.go)
  ownership check, endpoint lookup, delivery upsert, event update and
  [lifecycle aggregation](../../internal/lifecycle/aggregator.go). The
  generator schedules arrivals at absolute offsets. Busy slots cause
  skipped arrivals. Authentication and ingress network time are excluded.
- [Delivery](../../internal/delivery/worker.go) runs the actual worker,
  including exhausted-lease checks, sorted atomic claim, tenant-scoped
  event and endpoint reads, HTTP to a loopback 204 sink, lease-fenced
  update, lifecycle aggregation and attempt insert. Request timeout 10 s,
  lease 30 s, max attempts 8, no endpoint rate limit or signing.
  Poll interval is workers / rate seconds. Workers start together and each
  handles one delivery per poll. Busy workers can miss ticks. Changing the
  worker count also changes the tick interval and burst size.
- Both paths use the same collections, Go driver client and
  [Relay indexes](../../internal/database/indexes.go). There is no
  reconciler. Mixed runs can claim newly ingested rows, but a large initial
  queue can keep the worker on seeded rows for the entire trial. Empty-start
  runs measure the live pipeline separately.

### Reading the metrics

- `Target` is offered events or nominal polls over the whole window.
  `Started` counts admitted handler requests or issued findAndModify commands.
  The worker ticker determines actual poll demand.
  `SuccessPerSec` counts only in-window HTTP 202 responses or acknowledged
  delivered updates divided by the configured seconds. `Late` tracks
  observed successes crossing the cutoff. `Skipped` is unadmitted ingress,
  `EmptyClaims` counts claim replies without a row.
- Latency percentiles use nearest ranks of successful in-window operations.
  Ingress spans handler entry to return. Delivery starts at the claim command
  and ends at the successful update acknowledgement, matching the claimed
  delivery ID and driver request ID. This includes HTTP and intervening
  checkouts. It excludes the preceding exhausted-lease query and initial
  checkout, plus subsequent aggregation and attempt logging. Those still
  consume worker time and pool capacity. `ClaimCommandMS` measures successful
  claim commands including empty results. `FromEnqueueMS` starts at the
  document's millisecond-resolution creation time, including seed setup.
- `Errors` and `Timeouts` (a subset) are counts with percentages of
  `Started`. Ingress counts non-202 responses and expired request contexts.
  Delivery counts persisted failed attempts, identifying HTTP timeouts from
  timeout/deadline text. `WorkerErrors` separately counts processing
  failures. Driver command failures/timeouts and failed checkouts are
  shared counters. These can overlap and cannot identify every best-effort
  failure. Zero samples yield null percentiles.
- At cutoff the worker is canceled and admitted handlers finish.
  `ShutdownAttempts` separates canceled HTTP attempts. In-flight commands
  can leave processing leases or committed writes without observed replies.
  Final queue counts include those outcomes and late handler writes.
  No drain is performed. Backlog is pending plus processing.
- Pool utilization integrates checked-out connections over time divided by
  max pool size. Checkout duration includes connection creation and driver
  overhead. It is an upper bound on time waiting for a free slot.
  Server-wide `serverStatus` deltas include keys and documents examined and
  write conflicts. They cannot attribute a scan or conflict to one query.
  Linux cgroup v2 CPU usage (100% = one core) and final memory including cache
  cover the MongoDB container, including small sampling and shutdown costs.
  The Go client runs outside it. Missing counters are null.
