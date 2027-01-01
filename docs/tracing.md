# Tracing webhook delivery

Tracing is off by default. To follow an event from ingestion through the queue, set these values on **every** Relay instance and restart them. The collector must accept OTLP/HTTP protobuf.

```dotenv
RELAY_TRACING_ENABLED=true
RELAY_OTEL_EXPORTER_OTLP_ENDPOINT=http://localhost:4318
RELAY_TRACING_SAMPLE_RATE=0.1
OTEL_SERVICE_NAME=relay
OTEL_RESOURCE_ATTRIBUTES=deployment.environment.name=development
```

- The first three settings default to `false`, `http://localhost:4318` and `0.1`. The endpoint is an HTTP(S) base URL. Relay appends `/v1/traces` after any path prefix. Omit credentials, query strings and fragments.
- Set `RELAY_TRACING_SAMPLE_RATE` to a finite fraction from `0` through `1` for new traces.
- The default service name is `relay`. Standard OpenTelemetry resource attributes apply to every span. Only put non-sensitive deployment metadata there.

## Which requests are sampled?

Relay uses [parent-based sampling](https://opentelemetry.io/docs/specs/otel/trace/sdk/#parentbased). With tracing enabled, the event API makes one decision and workers carry it through delivery and retries.

| Incoming W3C `traceparent` | Decision |
| --- | --- |
| Valid, sampled | Continue recording even at rate `0`. |
| Valid, unsampled | Continue without recording even at rate `1`. |
| Missing or invalid | Start a new trace at the configured rate. |

Callers can therefore influence export volume. The rate does not cap it. To stop exporting entirely, set `RELAY_TRACING_ENABLED=false`.

## Try it locally

Save this as `collector.yaml` and start the [OpenTelemetry Collector](https://opentelemetry.io/docs/collector/configuration/) with `otelcol --config=collector.yaml`. Run Relay on the same host, set the sampling rate to `1`, register a webhook and [submit an event](../README.md#sending-events). The debug exporter prints spans to the collector log.

```yaml
receivers:
  otlp:
    protocols:
      http:
        endpoint: 127.0.0.1:4318

exporters:
  debug:
    verbosity: detailed

service:
  pipelines:
    traces:
      receivers: [otlp]
      exporters: [debug]
```

For Docker Compose, `localhost` inside Relay is the Relay container. Use a reachable collector address, such as `http://collector:4318` for a collector on the same private network listening on the container interface. The included Compose file passes through the settings above. It does not start a collector. For production, use a trusted collector, HTTPS across network boundaries and a trace backend in place of the debug exporter.

## Read a trace

```text
POST /v1/events
├── event.persist
└── event.fanout
    └── delivery.claim
        └── delivery.attempt
            ├── POST webhook
            └── delivery.claim        (after retry.scheduled)
                └── delivery.attempt
                    └── POST webhook
```

The request can finish before a worker picks up a delivery. Relay saves only `traceparent` on new events and deliveries in MongoDB, including unsampled ones. A retry advances the parent with the lease-checked scheduling write. A missing or malformed field allows a worker to start a new trace. No migration or extra index is required.

- Replaying a failed event links the replay request to the original event. Only requeued deliveries pick up the new context.
- Reconciliation links each orphan, incomplete fan-out or stale parent repair to its event. Existing deliveries keep their own parent during fan-out repair. `reconcile.leases` covers the bulk lease sweep separately.
- The client span records webhook status and timing. Relay does not forward trace headers to webhook destinations. Spans omit request and response bodies, credentials, URLs, IDs from the application and free-form errors. Relay ignores `baggage` and `tracestate` on ingress. The Prometheus metrics are unchanged.

The batch exporter queues up to 2,048 spans, sends at most 512 per batch and uses a three-second export timeout. A full queue drops spans. It never waits for a collector on the delivery path. Invalid Relay configuration fails startup. If SDK initialization fails, Relay warns and continues without tracing. Missing spans do not imply a failed delivery. Check the delivery and attempt records.

## Measure overhead

Point `MONGODB_TEST_URI` at a disposable MongoDB 7 instance. The benchmark creates an indexed database per case, ingests events concurrently through the HTTP handler and waits for all successful attempts to be persisted. It uses four producers with `-cpu=2`, four workers, one local webhook and a loopback OTLP receiver. The stalled case blocks the first export before timing starts. Provider setup and shutdown are outside the timer.

```shell
go test ./internal/handlers -run '^$' -bench '^BenchmarkDeliveryTracing$' \
  -benchmem -cpu=2 -benchtime=384x -count=8
```

The table summarizes eight runs of 384 events per case on an Apple M1 Max with Go 1.27.4 and MongoDB 7 in a one-CPU container. The case order rotated between runs. Values are medians. Time per delivery is total elapsed time divided by 384. The p95 column measures just the ingestion request.

| Sampling | ms/delivery | Ingest p95 (ms) | Allocated bytes/delivery |
| --- | ---: | ---: | ---: |
| Disabled | 2.246 | 40.48 | 212,589 |
| 10% | 2.208 | 41.51 | 217,788 |
| 100% | 2.268 | 41.16 | 227,287 |
| 100%, stalled | 2.229 | 41.81 | 222,834 |

The elapsed-time ranges overlapped across all four cases. Full sampling added about 14.7 kB of allocations per delivery in this workload. These results include MongoDB and loopback HTTP costs and do not predict production throughput.
