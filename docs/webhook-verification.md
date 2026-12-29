# Verifying Relay Webhook Signatures (Python)

Relay signs every outbound webhook request with HMAC-SHA256. This document shows how to verify a request in Python: first with a framework-independent function, then with FastAPI and Flask integrations.

The signing scheme matches `internal/security/signature.go`. If you are implementing a receiver in another language, use the Go signer as the source of truth.

## Headers

Every signed request carries two headers:

| Header              | Value                             | Example      |
| ------------------- | --------------------------------- | ------------ |
| `X-Relay-Timestamp` | Unix timestamp in seconds         | `1700000000` |
| `X-Relay-Signature` | `v1=` + lowercase hex HMAC-SHA256 | `v1=5f2c...` |

If the endpoint has no signing secret configured, neither header is present. Relay does not sign unsigned endpoints.

## How the signature is computed

```text
signature = "v1=" + hex(HMAC-SHA256(secret, "<timestamp>." + body))
```

Where:

- `<timestamp>` is the decimal string from `X-Relay-Timestamp`.
- `.` is a literal period.
- `body` is the raw request body bytes.

**Use the raw body bytes.** Do not parse the JSON and re-serialize it. Key order, whitespace, and number formatting can change. Verification will fail on a valid signature if the bytes differ.

## Freshness

The timestamp is Unix seconds. Relay's `VerifyWithFreshness` accepts timestamps within:

```text
|now - timestamp| <= maxAge
```

The default window is five minutes. The window is symmetric: a timestamp from the future is also rejected.

Enforce the same window in your receiver to prevent replay attacks.

## Secret

The secret is the endpoint's `signing_secret`, generated when the endpoint is created and shown only once at creation time.

Keep it in an environment variable or a secret manager. Never commit it or log it.

## Framework-independent verification

The following function verifies the signature without depending on a web framework.

```python
import hashlib
import hmac
import time


def verify_relay_signature(
    secret: str,
    timestamp: str,
    signature: str,
    body: bytes,
    max_age_seconds: int = 300,
) -> bool:
    """Verify a Relay webhook signature.

    Args:
        secret: The endpoint's signing secret.
        timestamp: The X-Relay-Timestamp header value.
        signature: The X-Relay-Signature header value.
        body: The raw request body bytes.
        max_age_seconds: Freshness window; default 300 (5 minutes).

    Returns:
        True if the signature is valid and fresh, False otherwise.
        Never raises on malformed input.
    """
    if not secret or not timestamp or not signature:
        return False

    # 1. Parse the timestamp (Unix seconds).
    try:
        ts = int(timestamp)
    except ValueError:
        return False

    # 2. Check freshness before spending HMAC cycles.
    #    Matches VerifyWithFreshness: symmetric window.
    if abs(int(time.time()) - ts) > max_age_seconds:
        return False

    # 3. Require the v1= prefix, as the Go signer does.
    if not signature.startswith("v1="):
        return False

    # 4. Compute the expected signature over "<ts>." + raw body.
    signed_payload = f"{ts}.".encode("utf-8") + body
    expected = "v1=" + hmac.new(
        secret.encode("utf-8"),
        signed_payload,
        hashlib.sha256,
    ).hexdigest()

    # 5. Constant-time comparison.
    return hmac.compare_digest(expected, signature)
```

## FastAPI integration

FastAPI provides the raw request body through `await request.body()`.

Do not use a Pydantic model for the webhook body before verification. That would parse the JSON before the signature is checked.

```python
import os

from fastapi import FastAPI, Header, HTTPException, Request

from verify import verify_relay_signature

app = FastAPI()

SECRET = os.environ["RELAY_WEBHOOK_SIGNING_SECRET"]


@app.post("/webhooks/relay")
async def relay_webhook(
    request: Request,
    x_relay_timestamp: str | None = Header(default=None),
    x_relay_signature: str | None = Header(default=None),
) -> dict:
    body = await request.body()

    if not x_relay_timestamp or not x_relay_signature:
        raise HTTPException(
            status_code=400,
            detail="missing signature headers",
        )

    if not verify_relay_signature(
        secret=SECRET,
        timestamp=x_relay_timestamp,
        signature=x_relay_signature,
        body=body,
    ):
        raise HTTPException(
            status_code=401,
            detail="invalid signature",
        )

    # Only now is it safe to parse the body.
    payload = await request.json()

    return {"received_event_id": payload.get("event_id")}
```

## Flask integration

Flask exposes the raw body through `request.get_data()`. It returns bytes and caches the body by default.

Do not use `request.get_json()` before verification.

```python
import os

from flask import Flask, abort, request

from verify import verify_relay_signature

app = Flask(__name__)

SECRET = os.environ["RELAY_WEBHOOK_SIGNING_SECRET"]


@app.post("/webhooks/relay")
def relay_webhook():
    body = request.get_data()

    timestamp = request.headers.get("X-Relay-Timestamp", "")
    signature = request.headers.get("X-Relay-Signature", "")

    if not timestamp or not signature:
        abort(400, description="missing signature headers")

    if not verify_relay_signature(
        secret=SECRET,
        timestamp=timestamp,
        signature=signature,
        body=body,
    ):
        abort(401, description="invalid signature")

    # Only now is it safe to parse.
    payload = request.get_json(force=True)

    return {"received_event_id": payload.get("event_id")}
```

## Common mistakes

### Parsing JSON before verifying

Calling `request.json()` in FastAPI or `request.get_json()` in Flask before verification can parse and re-serialize the body with different key ordering or whitespace.

The HMAC input no longer matches.

Always read the raw bytes first.

### Dropping the `v1=` prefix

The signature header always starts with `v1=`. If you compare without it, verification fails.

### Comparing with `==` instead of `hmac.compare_digest`

Ordinary string comparison can short-circuit and leak timing information. Use `hmac.compare_digest` for constant-time comparison.

### Skipping the freshness check

A valid signature from last week is still cryptographically valid. Without a freshness window, a replayed request may be accepted.

Enforce:

```text
|now - timestamp| <= 300 seconds
```

### Using milliseconds

`X-Relay-Timestamp` is Unix seconds.

The Go signer uses:

```go
strconv.FormatInt(timestamp, 10)
```

where `timestamp` is `time.Now().Unix()`.

### Using the wrong separator

The canonical message is:

```text
<timestamp>.<body>
```

That means the timestamp, a literal period, and then the raw body bytes. There are no spaces or newlines added.

## Verifying against Relay's signer

To confirm that a Python receiver matches Relay, generate a signature with the Go signer and verify it in Python.

From the repository root, use a small Go program or test:

```go
signer, _ := security.NewSigner("your-secret-at-least-32-chars")
ts := security.TimestampNow()
sig := signer.SignBody(ts, []byte(`{"event_id":"abc"}`))

fmt.Println(ts, sig)
```

Then verify it in Python:

```python
verify_relay_signature(
    secret="your-secret-at-least-32-chars",
    timestamp="<ts from Go>",
    signature="<sig from Go>",
    body=b'{"event_id":"abc"}',
)  # -> True
```

Modify one byte of the body or change the timestamp, and verification should return `False`.

This confirms that your receiver uses the same signing algorithm as Relay.

## Compatibility reference

The Python implementation matches the Go implementation in `internal/security/signature.go`:

| Property         | Relay implementation       | Python implementation    |
| ---------------- | -------------------------- | ------------------------ |
| Algorithm        | HMAC-SHA256                | HMAC-SHA256              |
| Signed message   | `<timestamp>.<body>`       | `<timestamp>.<body>`     |
| Timestamp        | Unix seconds               | Unix seconds             |
| Signature prefix | `v1=`                      | `v1=`                    |
| Digest encoding  | Lowercase hexadecimal      | Lowercase hexadecimal    |
| Freshness        | Symmetric max-age window   | Symmetric max-age window |
| Comparison       | Constant-time verification | `hmac.compare_digest`    |

**Security reminder:** Signature verification establishes authenticity and integrity of the signed request. It does not by itself provide event deduplication or exactly-once processing. Receivers should also use event identifiers or idempotency controls when processing webhook events.
