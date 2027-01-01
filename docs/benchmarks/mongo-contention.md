# MongoDB contention during ingestion and delivery

[Issue #77](https://github.com/rajputomsingh/Relay/issues/77) asks how
ingestion and delivery interact on one MongoDB client. In four-second
trials at 400 offered events/s with 1,600 pending rows, mixing the paths
reduced delivery from
398.50 to 299.00/s. The p95 claim command rose from 7.28 to 24.31 ms.
Pool checkout p95 was under 1 µs in both cases. Starting mixed with an empty
queue instead yielded 399.00 deliveries/s. Queue depth materially changed
the result. Over 30 seconds, seeded mixed delivery fell to 134.70/s
while empty-start delivery held at 399.87/s. See the [longer runs](#thirty-second-mixed-follow-up)
before using short trials for sizing.

## Four-second results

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

## Thirty-second mixed follow-up

[Seven additional runs](../../bench/mongo-contention/long.jsonl) on the
same machine, image and driver each started a fresh container. We fixed
the initial pending count to the matching four-second case. Leaving the
default in place would multiply the starting queue by 7.5. Each condition
ran **once**, with 32 handler slots, four workers and pool minimum zero.
These are individual observations, separate from the short-run medians.

| Offered/s | Seed | Max pool | I/s | I p95 / p99 ms | D/s | D p95 / p99 ms | Skipped | Pool % | Checkout p95 / p99 µs |
| ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 80 | 320 | 24 | 80.00 | 8.01 / 9.67 | 80.00 | 12.24 / 14.83 | 0 | 4.5 | 2.46 / 13.25 |
| 400 | 1600 | 24 | 399.97 | 5.97 / 6.95 | 134.70 | 77.76 / 139.12 | 0 | 21.5 | 0.58 / 1.04 |
| 400 | 0 | 24 | 399.97 | 3.92 / 4.41 | 399.87 | 2.69 / 3.27 | 0 | 11.8 | 0.58 / 1.38 |
| 400 | 1600 | 4 | 399.77 | 24.18 / 27.39 | 138.13 | 56.83 / 109.10 | 0 | 98.2 | 2974.42 / 4222.08 |
| 1200 | 4800 | 24 | 1199.90 | 4.70 / 7.47 | 40.07 | 231.59 / 847.12 | 0 | 32.9 | 0.54 / 1.00 |
| 1200 | 0 | 24 | 1199.90 | 5.44 / 7.88 | 108.07 | 120.11 / 321.30 | 0 | 33.7 | 0.63 / 1.54 |
| 1200 | 4800 | 4 | 707.97 | 60.27 / 64.65 | 48.70 | 115.77 / 208.83 | 14730 | 98.2 | 8458.42 / 10522.83 |

The timeline uses existing driver callbacks to avoid load from polling.
For runs of at least five seconds it records acknowledged fan-out upserts
and delivered writes in five-second intervals, including a shorter last
interval if needed. Outstanding equals the seed plus cumulative upserts
minus delivery acknowledgements. This estimates pending plus processing for
a 204 sink with no terminal failures. The final queue is reconciled below. Latency
columns below refer to the claim command alone, grouped by completion time.

| Offered/s | Seed | Max pool | Outstanding at 5, 10, 15, 20, 25, 30 s | Final queue | D/s first → last 5 s | Claim p95 ms first → last 5 s |
| ---: | ---: | ---: | --- | ---: | ---: | ---: |
| 80 | 320 | 24 | 320 → 320 → 320 → 320 → 320 → 320 | 320 | 80.0 → 80.0 | 4.48 → 12.22 |
| 400 | 1600 | 24 | 2110 → 3222 → 4654 → 6213 → 7862 → 9559 | 9559 | 298.0 → 60.6 | 27.76 → 138.52 |
| 400 | 0 | 24 | 4 → 4 → 4 → 4 → 4 → 4 | 4 | 399.2 → 400.0 | 0.96 → 1.09 |
| 400 | 1600 | 4 | 2131 → 3223 → 4610 → 6134 → 7759 → 9453 | 9456 | 293.4 → 61.4 | 13.85 → 102.84 |
| 1200 | 4800 | 24 | 10355 → 16104 → 21928 → 27796 → 33687 → 39597 | 39598 | 88.8 → 18.0 | 102.35 → 297.11 |
| 1200 | 0 | 24 | 3982 → 9456 → 15172 → 20986 → 26859 → 32757 | 32758 | 403.2 → 20.4 | 19.03 → 689.14 |
| 1200 | 4800 | 4 | 8976 → 12658 → 16017 → 19134 → 21975 → 24596 | 24609 | 87.0 → 27.0 | 19.07 → 173.08 |

The seven trials recorded zero handler errors, failed attempts, timeouts,
worker processing errors and failed checkouts. Of 146,400 scheduled arrivals,
14,730 were skipped and 46 accepted requests finished after cutoff. Final
delivered counts matched the in-window acknowledgements in all seven.
Late upserts can raise the final queue above the last timeline value.

**Count reconciliation.** Final queue in this table uses starting rows +
accepted requests (including late 202s) − stored delivered rows. Every
event has one destination and no delivery failed. Two first-pass raw
pending + processing sums exceed this balance by one (9,560 and 39,599,
both seeded pool-24 trials). Separate status reads can straddle a claim
still executing during cancellation. We retained those original JSON
records. The harness now groups all states in one aggregation and checks
the row total against seed and accepted requests when ingress has no errors.
The timing window ends before either counting method runs.

[Two additional 30-second checks](../../bench/mongo-contention/queue-check.jsonl)
with the new aggregation reconciled exactly. With pool 24 and the original
seeds, 400/s produced 399.97 ingested and 131.90 delivered per second
(delivery p95/p99 77.78/139.48 ms, 9,643 left). At 1,200/s the corresponding
rates were 1,199.83 and 39.37 (233.10/973.57 ms, 39,619 left). Neither run
skipped arrivals. The large p99 variation at 1,200/s warrants caution.

### Why the longer runs differ

With 400/s and pool 24, the first five seconds reproduced the four-second
delivery rate closely (298 versus 299/s). By the last five seconds only
60.6/s completed. Checkout p95 over 30 seconds was 0.58 µs, while the p95
claim command went from 27.76 to 138.52 ms. Server-wide documents examined
reached 22,900,184 versus 204,531 at the same rate from empty. At 80/s
the outstanding count stayed constant but claim p95 still rose. Pending
depth alone cannot explain every change. Completed rows also accumulate.

The default MongoDB slow log offers a narrower view. In the seeded 400/s
pool-4 run, all 46 logged slow delivery claims reported an index scan on
`{ tenant_id: 1, event_id: 1 }` and a sort. In the seeded 1,200/s pool-24
run, all 257 reported that scan, 255 reported a sort and the median was
27,871 documents examined per logged claim. At 1,200/s from empty, 144 of
213 slow claims used the tenant/endpoint/status index and the other 69
reported due and lease index scans. These records included write conflicts.
The global claim tests for a valid tenant and does not constrain
event ID. A growing scan and competing updates are consistent with the
higher claim latency. These are selected slow operations (at least 100 ms
here), possibly including interrupted claims. They cannot establish the
plan for all claims or attribute the slowdown to a single cause.

To inspect this subset, run the following in another terminal while the
trial is running. Use the exact container name printed to stderr for that
trial. This optional check uses jq and reads the existing logs.

```sh
name='relay-contention-REPLACE_WITH_PRINTED_SUFFIX'
docker logs -f "$name" | jq -c 'select(.msg == "Slow query" and
  .attr.command.findAndModify == "deliveries") |
  .attr | {planSummary, hasSortStage, docsExamined, writeConflicts, durationMillis}'
```

## What to try by offered rate

These comparisons assume one endpoint per event. The tested points do
not establish capacity boundaries.

- **Below 100 events/s (80 tested).** With four workers and pool 24, the
  queue stayed at 320 for 30 seconds, with no spare polling capacity to
  drain it. Delivery p95 rose from 6.75 ms in the short trials to 12.24 ms.
  In the short tests one worker held 80/s with a 3.95 ms p95, and pool 4
  separately held 80/s with four workers. Evaluate those settings separately
  over a longer window before reducing either. Monitor claim time as
  history grows. The current per-event path kept pace.
- **100–1,000 events/s (400 tested).** Pool 24 with four workers kept up
  from empty (399.87/s), but delivered only 134.70/s with 1,600 initial
  rows versus 299/s in four seconds. Monitor the rate of queue growth and
  test recovery from a burst. Pool 4 reached 98.2% utilization and
  ingress p95 rose to 24.18 ms versus 5.97 ms with pool 24. Prefer the
  larger tested pool for ingress latency in this scenario. Neither cleared
  the backlog. Four workers outperformed one in seeded short runs (299
  versus 180.50/s). Long single-worker performance remains unmeasured.
- **Above 1,000 events/s (1,200 tested).** Pool 24 admitted every request
  while pool 4 skipped 40.9% of scheduled arrivals. The lower delivery
  latency with pool 4 came with less admitted work. Pool 24 protected
  ingress but delivered only 40.07/s over 30 seconds with 4,800 initial
  rows, down from 93.50/s in four seconds. Even from empty, delivery fell
  from 403.2/s to 20.4/s within the run. Treat this as overload. Short runs
  with four workers beat one by 12.75 deliveries/s but increased claim p95
  from 12.95 to 79.81 ms. Investigate sorted scans and concurrent writes
  before increasing worker count or pool limits further.

### Limits

The worker checks expired leases before claiming. Its claim matches pending
and expired processing rows, then sorts by `next_attempt_at` and `created_at`.
The existing `idx_delivery_due` and `idx_delivery_lease` start with status and
include a time field. Slow log samples cannot establish whether a missing
sort key caused the slowdown. Compare execution stats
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

## Metrics scrapes

For [#247](https://github.com/rajputomsingh/Relay/issues/247), ingestion,
delivery and metrics shared one MongoDB client. The driver counted command starts separately for
requests (`Scrape.Commands`) and refreshes (`Scrape.RefreshCommands`).
Each trial started with 4,096 pending deliveries. At four scrapes/s, the
original handler issued 660 commands in 11 seconds. The snapshot handler
issued **zero** during requests and 60 during four refreshes.

These are in-process handler times for **successful, in-window** responses.
Each cell in the first three rows is the median of three trial percentiles.
The last two rows show individual trials with the default 15 s refresh.

| Mode | Scrapes/s | Refresh | Before p50 / p95 / p99 ms | After p50 / p95 / p99 ms | Commands per trial, before → after |
| --- | ---: | ---: | ---: | ---: | ---: |
| ingestion-only | 4 | 3 s | 30.859 / 55.558 / 126.298 | 0.009 / 0.027 / 0.113 | 660 → 60 |
| delivery-only | 4 | 3 s | 30.846 / 44.761 / 62.404 | 0.013 / 0.034 / 0.066 | 660 → 60 |
| mixed | 4 | 3 s | 33.333 / 71.476 / 116.709 | 0.020 / 0.052 / 0.124 | 660 → 60 |
| mixed, 32 s (1) | 1 | 15 s | 32.012 / 45.642 / 73.628 | 0.012 / 0.116 / 0.291 | 480 → 45 |
| mixed, 32 s (2) | 1 | 15 s | 30.835 / 56.736 / 59.852 | 0.012 / 0.062 / 0.073 | 480 → 45 |

Across these 11 trials, 460/460 scrapes succeeded before and 449/460
after. Scraping began alongside the first refresh. Each snapshot trial
recorded one HTTP 503, consistent with [cold startup](../observability.md).
No scrapes were skipped, timed out or finished late. Of 5,200 scheduled
POSTs, 50 were skipped before and 21 after. One original mixed trial had a
902.645 ms scrape p95. The host was shared and the runs were sequential,
so avoid inferring ingestion or delivery speedups from these results.

**Equal command count.** Repeating both 32 s trials at a 1 s refresh
cost 480 commands per trial, all in the background. Each had 31 successes
and one 503. Successful scrape p95 was 0.176 and 0.146 ms. Refreshing
more often than scrapers poll can **increase** database work. Each process
refreshes independently, even without scrapers.

Raw trials are in [metrics-before.jsonl](../../bench/mongo-contention/metrics-before.jsonl)
([benchmark only](https://github.com/rajputomsingh/Relay/commit/3d604d3661cfb9516de7b1e1dcb06f6757948450))
and [metrics-after.jsonl](../../bench/mongo-contention/metrics-after.jsonl)
([snapshots](https://github.com/rajputomsingh/Relay/commit/0786cc87ec3057079d99aadcd870e2786ac61b41)).
The last two snapshot records are the equal-count control.
Use the Docker setup below. These runs used Go 1.27.4 on darwin/arm64
(M1 Max) and a local Docker wrapper that pinned MongoDB 7.0.32
(`mongo@sha256:32979a1189dfdc44da3f5ed40d910495f5ad8f6f7f77556646f890a30b2d3f56`)
with one CPU, 1 GiB memory and no swap.

```sh
export GOMAXPROCS=1
measure_scrapes() {
  go run ./bench/mongo-contention -workers 2 -rate 40 -backlog 4096 \
    -ingesters 8 -max-pool 8 "$@"
}
# Omit -refresh-seconds on the original handler. Run the control only with snapshots.
measure_scrapes -mode all -scrapes 4 -seconds 11 -repeat 3 -refresh-seconds 3
measure_scrapes -mode mixed -scrapes 1 -seconds 32 -repeat 2
measure_scrapes -mode mixed -scrapes 1 -seconds 32 -repeat 2 -refresh-seconds 1
```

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
sh bench/mongo-contention/long.sh > /tmp/relay-contention-long.jsonl

# Reproduce the two count checks
for rate in 400 1200; do
  go run ./bench/mongo-contention -mode mixed -seconds 30 -workers 4 \
    -ingesters 32 -rate "$rate" -backlog "$((4 * rate))" -max-pool 24
done > /tmp/relay-queue-check.jsonl
```

[Four-second output](../../bench/mongo-contention/results.jsonl) contains
one JSON object per trial. The [matrix](../../bench/mongo-contention/matrix.sh)
runs the three modes in order, then three mixed variants, for each rate.
Allow about five minutes for that matrix and four more for the
[30-second script](../../bench/mongo-contention/long.sh). To test an empty queue set `-backlog 0`. To isolate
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
- Four seconds per trial with three repetitions in the original matrix,
  30 seconds once per condition in the follow-up. 32 concurrent handler slots,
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
