# Deployment Guide

This guide covers deploying Relay with Docker Compose, configuring authentication, securing the Prometheus metrics endpoint, and operating Relay in production.

## 1. Prerequisites

Before deploying Relay, ensure you have:

- Docker Engine installed.
- Docker Compose v2 installed.
- A reachable MongoDB instance.
- Securely generated API credentials.
- TLS termination configured through a reverse proxy or load balancer for production deployments.

## 2. Authentication architecture

Relay separates tenant API authentication from operator-only metrics authentication.

| Component                 | Credential               | Purpose                                     |
| ------------------------- | ------------------------ | ------------------------------------------- |
| Tenant API routes         | `RELAY_API_KEY`          | Authenticates tenant API requests           |
| Legacy tenant mapping     | `RELAY_LEGACY_TENANT_ID` | Associates the legacy API key with a tenant |
| Operator metrics endpoint | `RELAY_METRICS_API_KEY`  | Authenticates requests to `GET /metrics`    |
| Prometheus                | Operator metrics key     | Authenticates its metrics scrape requests   |

The authentication boundaries are intentional:

- Tenant API routes use `RELAY_API_KEY` and `RELAY_LEGACY_TENANT_ID`.
- `GET /metrics` uses only `RELAY_METRICS_API_KEY`.
- The tenant API key cannot authenticate against `/metrics`.
- The operator metrics key cannot authenticate against tenant API routes.
- The operator metrics credential must never be distributed to tenant applications.

Both API keys must contain at least 32 characters. Generate them independently.

## 3. Environment configuration

Copy the example environment file:

```bash
cp .env.example .env
```

Configure the required variables:

```dotenv
APP_ENV=production
PORT=8080

MONGODB_URI=mongodb://mongo:27017
MONGODB_DATABASE=relay

# Tenant API authentication
RELAY_API_KEY=<your-tenant-api-key>
RELAY_LEGACY_TENANT_ID=<your-tenant-id>

# Independent operator authentication for GET /metrics
RELAY_METRICS_API_KEY=<your-operator-metrics-key>
```

Do not commit `.env` or place real credentials in source control.

### Required authentication variables

| Variable                 | Required | Description                                                                  |
| ------------------------ | -------- | ---------------------------------------------------------------------------- |
| `RELAY_API_KEY`          | Yes      | Tenant API bearer token. Minimum 32 characters.                              |
| `RELAY_LEGACY_TENANT_ID` | Yes      | Tenant identifier associated with the legacy API key.                        |
| `RELAY_METRICS_API_KEY`  | Yes      | Independent operator bearer token for `GET /metrics`. Minimum 32 characters. |

`RELAY_LEGACY_TENANT_ID` is an identifier, not a secret or API key. It must correspond to the tenant associated with the legacy API key.

## 4. Generating credentials

Generate two independent credentials.

### Linux / macOS

```bash
openssl rand -hex 32
openssl rand -hex 32
```

Use the first value for `RELAY_API_KEY` and the second value for `RELAY_METRICS_API_KEY`.

The two values must be different.

### Windows PowerShell

```powershell
$tenantKey = [System.Convert]::ToHexString(
    [System.Security.Cryptography.RandomNumberGenerator]::GetBytes(32)
).ToLowerInvariant()

$metricsKey = [System.Convert]::ToHexString(
    [System.Security.Cryptography.RandomNumberGenerator]::GetBytes(32)
).ToLowerInvariant()

Write-Host "RELAY_API_KEY=$tenantKey"
Write-Host "RELAY_METRICS_API_KEY=$metricsKey"
```

Store these credentials securely and configure them in your deployment environment.

Do not reuse the tenant credential for Prometheus.

## 5. Configuring Prometheus authentication

Prometheus authenticates against Relay's `/metrics` endpoint using the dedicated operator credential.

The repository's `prometheus.yml` should contain:

```yaml
scrape_configs:
  - job_name: "relay"
    scrape_interval: 15s
    metrics_path: /metrics
    scheme: http

    authorization:
      type: Bearer
      credentials_file: /etc/prometheus/secrets/relay_metrics_api_key

    static_configs:
      - targets: ["host.docker.internal:8080"]
```

The credentials file must contain exactly the same value as `RELAY_METRICS_API_KEY`.

### Create the Prometheus secret file

Create the host-side directory:

**Linux / macOS**

```bash
mkdir -p monitoring/secrets

printf '%s' "$RELAY_METRICS_API_KEY" \
  > monitoring/secrets/relay_metrics_api_key

chmod 600 monitoring/secrets/relay_metrics_api_key
```

**Windows PowerShell**

First, ensure the operator key is available in the current PowerShell session:

```powershell
$env:RELAY_METRICS_API_KEY = "<your-operator-metrics-key>"
```

Then create the secret file:

```powershell
New-Item -ItemType Directory -Force .\monitoring\secrets |
    Out-Null

[System.IO.File]::WriteAllText(
    (Join-Path $PWD "monitoring/secrets/relay_metrics_api_key"),
    $env:RELAY_METRICS_API_KEY
)
```

The file must contain the same credential configured in Relay.

The `monitoring/secrets/` directory is excluded from version control. Never commit the generated secret file.

### Docker Compose secret mount

The monitoring Compose configuration mounts the file read-only:

```yaml
volumes:
  - ./prometheus.yml:/etc/prometheus/prometheus.yml:ro
  - ./monitoring/secrets/relay_metrics_api_key:/etc/prometheus/secrets/relay_metrics_api_key:ro
```

The path inside the container must match the path configured in `prometheus.yml`.

## 6. Deploying with Docker Compose

Ensure `.env` contains all required variables:

```dotenv
RELAY_API_KEY=<your-tenant-api-key>
RELAY_LEGACY_TENANT_ID=<your-tenant-id>
RELAY_METRICS_API_KEY=<your-operator-metrics-key>
```

Create the Prometheus secret file as described above if you are deploying the monitoring stack.

Validate the Compose configuration:

```bash
docker compose config
```

Start Relay:

```bash
docker compose up -d
```

Check the running services:

```bash
docker compose ps
```

Inspect Relay logs:

```bash
docker compose logs -f relay
```

The Compose configuration requires the authentication variables. If `RELAY_LEGACY_TENANT_ID` or `RELAY_METRICS_API_KEY` is missing, Compose will reject the configuration instead of silently starting with incomplete authentication settings.

## 7. Deploying the monitoring stack

Create `monitoring/secrets/relay_metrics_api_key` before starting Prometheus.

Validate the monitoring configuration:

```bash
docker compose -f docker-compose.monitoring.yml config
```

Start the monitoring services:

```bash
docker compose -f docker-compose.monitoring.yml up -d
```

Inspect Prometheus logs:

```bash
docker compose -f docker-compose.monitoring.yml logs -f prometheus
```

Open the Prometheus UI and navigate to:

```text
http://localhost:9090/targets
```

The Relay target should become healthy when:

- Relay is running and reachable.
- `RELAY_METRICS_API_KEY` is configured in Relay.
- The mounted Prometheus secret contains the same operator key.
- Prometheus is configured to use the correct credentials file.

## 8. Upgrading an existing deployment

This authentication change introduces a new required operator credential and makes the legacy tenant mapping explicit.

Before upgrading an existing deployment:

1. Identify the tenant associated with the existing `RELAY_API_KEY`.
2. Set `RELAY_LEGACY_TENANT_ID` to that tenant's identifier.
3. Generate a separate operator credential for `RELAY_METRICS_API_KEY`.
4. Add both variables to the Relay deployment environment.
5. Create `monitoring/secrets/relay_metrics_api_key` with the same operator credential.
6. Confirm `prometheus.yml` references the new metrics secret path.
7. Validate both Compose configurations.
8. Restart Relay and Prometheus.

For example:

```dotenv
RELAY_API_KEY=<existing-tenant-api-key>
RELAY_LEGACY_TENANT_ID=<existing-tenant-id>
RELAY_METRICS_API_KEY=<new-independent-operator-key>
```

Do not replace the existing tenant key with the operator key.

The tenant mapping must preserve the existing tenant association. Assigning an incorrect tenant identifier can cause requests authenticated with the legacy key to be associated with the wrong tenant.

Validate before restarting:

```bash
docker compose config

docker compose -f docker-compose.monitoring.yml config
```

Then restart the services:

```bash
docker compose up -d --force-recreate relay

docker compose -f docker-compose.monitoring.yml up -d --force-recreate prometheus
```

Expect a temporary metrics scrape interruption while credentials and services are being updated.

## 9. Credential rotation

Tenant and operator credentials are independent and can be rotated separately.

### Rotating the operator metrics key

1. Generate a new independent operator credential.
2. Update `RELAY_METRICS_API_KEY` in Relay's deployment environment.
3. Update `monitoring/secrets/relay_metrics_api_key` with exactly the same value.
4. Restart Relay.
5. Restart Prometheus.
6. Verify that the Relay target becomes healthy again.

Both services must use the same credential.

With the current single-key configuration, rotating the key may temporarily interrupt Prometheus scraping. Plan the restart accordingly.

### Rotating the tenant API key

1. Generate a new tenant API key.
2. Update `RELAY_API_KEY` in Relay's deployment environment.
3. Update the credential in every tenant application that uses it.
4. Restart or redeploy the affected services.
5. Verify tenant API requests.

Rotating the tenant API key does not require changing the Prometheus operator credential.

## 10. Verifying authentication boundaries

The following examples assume Relay is reachable at `localhost:8080`.

### Operator key can access metrics

```bash
curl -i \
  -H "Authorization: Bearer $RELAY_METRICS_API_KEY" \
  http://localhost:8080/metrics
```

Expected:

```text
HTTP/1.1 200 OK
```

### Tenant key cannot access metrics

```bash
curl -i \
  -H "Authorization: Bearer $RELAY_API_KEY" \
  http://localhost:8080/metrics
```

Expected:

```text
HTTP/1.1 401 Unauthorized
```

### Operator key cannot access tenant routes

```bash
curl -i \
  -H "Authorization: Bearer $RELAY_METRICS_API_KEY" \
  http://localhost:8080/v1/events
```

Expected:

```text
HTTP/1.1 401 Unauthorized
```

### Missing credentials cannot access metrics

```bash
curl -i http://localhost:8080/metrics
```

Expected:

```text
HTTP/1.1 401 Unauthorized
```

These checks verify that tenant and operator credentials are not interchangeable.

## 11. Troubleshooting

### Graceful shutdown

On SIGTERM or SIGINT, Relay cancels the delivery worker and reconciler and drains
HTTP requests. HTTP shutdown, waiting for both loops, and MongoDB disconnection
share a 15-second deadline. Relay logs a warning if the background loops do not
exit in time and proceeds with disconnection. Any delivery left in processing
is eligible for recovery after its lease expires (30 seconds from the claim);
assume a webhook might be sent again if its delivery result was not recorded.

### Relay refuses to start

Check that all required environment variables are configured:

- `MONGODB_URI`
- `RELAY_API_KEY`
- `RELAY_LEGACY_TENANT_ID`
- `RELAY_METRICS_API_KEY`

Both API keys must contain at least 32 characters.

Inspect Relay logs:

```bash
docker compose logs relay
```

### Prometheus returns 401 Unauthorized

The `/metrics` endpoint requires `RELAY_METRICS_API_KEY`, not `RELAY_API_KEY`.

Verify:

1. Relay has the operator key configured.
2. `monitoring/secrets/relay_metrics_api_key` contains the same key.
3. `prometheus.yml` references `/etc/prometheus/secrets/relay_metrics_api_key`.
4. `docker-compose.monitoring.yml` mounts the correct host file.
5. Relay and Prometheus have been restarted after credential changes.

Inspect Prometheus logs:

```bash
docker compose -f docker-compose.monitoring.yml logs prometheus
```

Test the endpoint directly:

```bash
curl -i \
  -H "Authorization: Bearer <operator-key>" \
  http://localhost:8080/metrics
```

A successful authenticated request returns HTTP 200. Missing or invalid credentials return HTTP 401.

### Prometheus cannot find the credentials file

Confirm that the host-side file exists:

```text
monitoring/secrets/relay_metrics_api_key
```

Check the volume mount in `docker-compose.monitoring.yml` and ensure the file is readable by the Prometheus container.

### MongoDB connection fails

Verify:

- `MONGODB_URI` points to a reachable MongoDB instance.
- MongoDB is running and accepting connections.
- The Relay container can reach MongoDB over the configured Docker network.
- Firewall rules and network policies permit the connection.

Inspect service status:

```bash
docker compose ps
```

Inspect MongoDB logs:

```bash
docker compose logs mongo
```

## 12. Production security checklist

Before exposing Relay to production traffic, verify:

- [ ] `RELAY_API_KEY` is independently generated and contains at least 32 characters.
- [ ] `RELAY_LEGACY_TENANT_ID` identifies the correct tenant.
- [ ] `RELAY_METRICS_API_KEY` is independently generated and contains at least 32 characters.
- [ ] Tenant and operator credentials are not reused.
- [ ] The operator credential is not exposed to tenant applications.
- [ ] Prometheus authenticates using the operator credential.
- [ ] `monitoring/secrets/relay_metrics_api_key` is not committed to version control.
- [ ] `.env` is not committed to version control.
- [ ] MongoDB is not exposed unnecessarily to the public internet.
- [ ] Relay is served behind TLS or a properly configured TLS-terminating reverse proxy.
- [ ] `RELAY_WEBHOOK_SIGNING_SECRET`, when webhook signing is configured, is stored securely.
- [ ] Private webhook destinations remain disabled unless explicitly required and controlled.

## 13. Environment variable reference

| Variable                          | Required | Default       | Description                                                                                                                                                                                                                                  |
| --------------------------------- | -------- | ------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| `APP_ENV`                         | No       | `development` | Application environment: development, test, or production.                                                                                                                                                                                   |
| `PORT`                            | No       | `8080`        | HTTP server port.                                                                                                                                                                                                                            |
| `MONGODB_URI`                     | Yes      | -             | MongoDB connection string.                                                                                                                                                                                                                   |
| `MONGODB_DATABASE`                | No       | `relay`       | MongoDB database name.                                                                                                                                                                                                                       |
| `RELAY_API_KEY`                   | Yes      | -             | Tenant API bearer token. Minimum 32 characters.                                                                                                                                                                                              |
| `RELAY_LEGACY_TENANT_ID`          | Yes      | -             | Tenant identifier associated with the legacy API key.                                                                                                                                                                                        |
| `RELAY_METRICS_API_KEY`           | Yes      | -             | Independent operator bearer token for `GET /metrics`. Minimum 32 characters.                                                                                                                                                                 |
| `RELAY_WEBHOOK_URL`               | No       | -             | Optional bootstrap URL for a default endpoint.                                                                                                                                                                                               |
| `RELAY_WEBHOOK_URL_ALLOW_PRIVATE` | No       | `false`       | Global SSRF bypass: allows private, loopback, link-local, and internal endpoint URLs for **every tenant**, across bootstrap validation, endpoint create/update, claim-time checks, and outbound dialing. Only enable on trusted deployments. |
| `RELAY_CLUSTER_RATE_LIMIT`        | No       | `false`       | Enables MongoDB-backed per-endpoint rate limiting shared across Relay instances. When false, rate limiting is process-local and N instances can reach N times the configured rate.                                                           |
| `RELAY_WEBHOOK_SIGNING_SECRET`    | No       | -             | HMAC-SHA256 signing secret for outbound webhooks. Minimum 32 characters when configured.                                                                                                                                                     |
| `RELAY_WORKER_POLL_SECONDS`       | No       | `2`           | Worker polling interval in seconds. Valid range: 1-60.                                                                                                                                                                                       |
| `RELAY_WORKER_CONCURRENCY`        | No       | `4`           | Number of parallel delivery workers. Valid range: 1-32.                                                                                                                                                                                      |

## 14. Rate Limiting: per-instance vs cluster-wide

By default, `rate_limit_rps` on an endpoint is enforced **per Relay instance**. With N running instances, an endpoint can receive up to N times its configured rate.

Set `RELAY_CLUSTER_RATE_LIMIT=true` to coordinate rate limiting across instances via a `rate_limits` collection in MongoDB. In this mode, the configured rate is enforced in aggregate across all instances.

### Failure behavior

If MongoDB is unavailable while cluster rate limiting is enabled, each instance falls back to its process-local token bucket and logs a warning. The aggregate rate may temporarily exceed the configured limit until MongoDB recovers. Monitor the `rate limiter mongo error` log entries to detect this.

The `rate_limits` collection is created on first use and does not require index setup. It holds one document per endpoint with a configured `rate_limit_rps`.

Delivery retry limits (`max_attempts`, valid range 1–20) are configured per endpoint via `/v1/endpoints` rather than a global environment variable.
