# Relay CLI

Use `relay-cli` to register a webhook destination, send an event and inspect delivery. With `listen` you can also forward events to a handler running on your machine.

[Local walkthrough](#local-walkthrough) · [Transcript](#walkthrough-transcript) · [Commands](#command-reference) · [Shell completion](#shell-completion)

## Installation

### Build from source

For the walkthrough, build the server and CLI from the **same checkout**. Older releases of `listen` can print the signing secret. Use a build that includes [the listener fixes](https://github.com/rajputomsingh/Relay/pull/263) before trying the signed examples.

From the repository root, with the Go version in [go.mod](../go.mod) or newer, run the commands for your shell.

```sh
# macOS or Linux
mkdir -p "$HOME/.local/bin"
go build -o "$HOME/.local/bin/relay-cli" ./cmd/relay-cli
export PATH="$HOME/.local/bin:$PATH"
relay-cli --version
```

```powershell
# Windows
$bin = Join-Path $HOME 'bin'
New-Item -ItemType Directory -Force $bin | Out-Null
go build -o "$bin\relay-cli.exe" ./cmd/relay-cli
$env:Path = "$bin;$env:Path"
relay-cli --version
```

### Download a release

Download the matching binary and `checksums.txt` from the **same** [release](https://github.com/rajputomsingh/Relay/releases). On macOS and Linux, `uname -m` reports your architecture.

| Platform | File |
| --- | --- |
| macOS, Apple silicon (`arm64`) | `relay-cli-darwin-arm64` |
| macOS, Intel (`x86_64`) | `relay-cli-darwin-amd64` |
| Linux, ARM64 (`aarch64`) | `relay-cli-linux-arm64` |
| Linux, x86-64 (`x86_64`) | `relay-cli-linux-amd64` |
| Windows, x64 | `relay-cli-windows-amd64.exe` |

On macOS or Linux, use the filename from the table. Check for `OK` before installing. On Linux, use `sha256sum -c -` in place of `shasum -a 256 -c -`.

```sh
file=relay-cli-darwin-arm64
awk -v file="$file" '$2 == file' checksums.txt | shasum -a 256 -c - &&
  mkdir -p "$HOME/.local/bin" &&
  install -m 755 "$file" "$HOME/.local/bin/relay-cli" &&
  export PATH="$HOME/.local/bin:$PATH"
```

In Windows PowerShell, run this from the download directory.

```powershell
$file = 'relay-cli-windows-amd64.exe'
$hash = (Get-FileHash $file -Algorithm SHA256).Hash
if ((Get-Content checksums.txt) -notcontains "$hash  $file") {
    throw 'Checksum mismatch'
}
$bin = Join-Path $HOME 'bin'
New-Item -ItemType Directory -Force $bin | Out-Null
Copy-Item $file "$bin\relay-cli.exe"
$env:Path = "$bin;$env:Path"
```

The PATH changes above last for this session. For future sessions, add the export to your shell startup file or add the Windows directory to your user PATH. Run `relay-cli --version` and `relay-cli --help` to check the installation.

## Local walkthrough

Follow one `order.paid` event to two paths on the same receiver. **Relay** delivers to the registered endpoint at `/orders`. **Your CLI** forwards a copy to `/local`. Only the first request counts toward endpoint health.

Use a disposable development environment with a fresh MongoDB on `127.0.0.1:27017`, ports 8080 and 9090 free, Go, Python 3, OpenSSL and curl. The example lets Relay reach private addresses and the server listens on all interfaces. Keep it off public networks. Use test keys only. Values passed in flags can appear in process listings.

### 1. Start the server and receiver

In the repository root, run `zsh -f` to open a fresh shell. Start with no Relay environment variables set. Keep this shell open through step 5. The temporary home keeps `login` away from your normal config. Stop if a setup command fails.

```zsh
umask 077
demo=$(mktemp -d) || exit 1
go build -o "$demo/" ./cmd/relay ./cmd/relay-cli || exit 1
cp examples/webhook_receiver.py "$demo/" || exit 1
cd "$demo" || exit 1
export PATH="$demo:$PATH"
export HOME="$demo"
RELAY_API_KEY=$(openssl rand -hex 32) || exit 1
HOOK_SECRET=$(openssl rand -hex 32) || exit 1

APP_ENV=development PORT=8080 RELAY_LEGACY_TENANT_ID=workshop \
  MONGODB_URI='mongodb://127.0.0.1:27017/?directConnection=true' \
  MONGODB_DATABASE=relay_tutorial RELAY_WEBHOOK_URL_ALLOW_PRIVATE=true \
  RELAY_API_KEY="$RELAY_API_KEY" RELAY_METRICS_API_KEY="$(openssl rand -hex 32)" \
  ./relay >server.log 2>&1 &
server=$!

RELAY_WEBHOOK_SIGNING_SECRET="$HOOK_SECRET" \
  python3 -u webhook_receiver.py >receiver.log 2>&1 &
receiver=$!
```

Wait until the server is ready and the receiver prints its listening address. If either process exits, check its log before continuing. Keep the logs private.

```zsh
curl -fsS http://127.0.0.1:8080/readyz
grep '^Receiver listening' receiver.log
relay-cli --help
```

### 2. Log in and register the receiver

```zsh
relay-cli login --api-key "$RELAY_API_KEY"
relay-cli endpoints list
relay-cli endpoints create --name orders --url http://127.0.0.1:9090/orders --secret "$HOOK_SECRET"
relay-cli endpoints list
```

Login saves the key. The first list request tests it against Relay. The second list should show `orders` with `ENABLED` set to `true`. Copy its **endpoint ID** for step 5.

### 3. Send an event and check delivery

```zsh
relay-cli events send --source shop --type order.paid --data '{"order_id":"o_42"}'
relay-cli events list --limit 1
grep -E '^(Path|Event-ID):' receiver.log
```

`Sent event` gives you the **event ID**. `accepted` means Relay received it. Delivery runs asynchronously. Repeat the list and log checks until `DELIVERY` reads `delivered` and `/orders` shows the same ID. If delivery fails, inspect `receiver.log` and check that both sides use the same secret.

### 4. Forward the same event locally

```zsh
relay-cli listen --forward-to http://127.0.0.1:9090/local --secret "$HOOK_SECRET"
```

The first poll includes recent events, so you don't need to send another one. Wait for `shop/order.paid` and `→ 200`, then press **Ctrl+C**. Compare the paths and IDs.

```zsh
grep -E '^(Path|Event-ID):' receiver.log
```

You should see `/orders` and `/local` with the same event ID. The example receiver verifies each signature before logging the request.

### 5. Check health and stop the demo

Replace `YOUR_ENDPOINT_ID` with the **endpoint ID** from step 2.

```zsh
relay-cli endpoints health YOUR_ENDPOINT_ID
```

With one successful delivery and no retries, expect one attempt, one success and a 100% success rate. A dash means there is no recorded timestamp for that outcome.

Run `jobs -l` to check that both jobs are still the ones you started. If so, stop them and leave the temporary shell.

```zsh
kill "$receiver" "$server"
wait
pwd
exit
```

Remove the temporary directory printed by `pwd`. It contains the saved key and local logs. Discard the test database with your disposable MongoDB instance.

## Walkthrough transcript

[Watch the terminal session](../assets/relay-cli.mp4?raw=1) or [open the animated preview](../assets/relay-cli.webp). The top pane runs the CLI. The lower pane filters the receiver log to show only paths and event IDs. Your times and IDs will differ.

| Time | What happens |
| --- | --- |
| 00:00 | `relay-cli --help` shows the workflow, examples and flags. |
| 00:10 | `login` saves the local API key to `~/.relay/config.json`. |
| 00:20 | The endpoint list starts empty. Creating `orders` registers `/orders` and the list shows it enabled. |
| 00:35 | `events send` returns an ID for `order.paid`. The receiver logs it at `/orders`. |
| 00:44 | The receiver pane opens. `tail` and `grep` show the path and event ID as requests arrive. |
| 00:50 | `events list --limit 1` shows `accepted` and `delivered` for that ID. |
| 00:57 | `listen --help` explains which events are forwarded first. |
| 01:05 | `listen` polls every two seconds and reports HTTP 200 for `/local`. |
| 01:20 | `/orders` and `/local` show the same ID. Ctrl+C stops the log viewer, then the listener. |
| 01:35 | `endpoints health` shows one successful attempt and zero failures in the last hour. |

## Command reference

Run `relay-cli` or `relay-cli --help` for the command list. Use `relay-cli help events send` or `relay-cli events send --help` for a single command. `-h` is short for `--help`. `-v` or `--version` prints the build version.

The root guide adapts to terminal height. Small or basic terminals, redirected output and subcommand help keep the standard text layout. Set `NO_COLOR=1` to turn off the dim wordmark and bold headings, or pipe `relay-cli --help` to `cat` for plain help without the wordmark.

### Authentication

- `relay-cli login --api-key KEY` saves a plaintext key in `~/.relay/config.json` (`$HOME\.relay\config.json` on Windows). Use a private account and protect the file. Login itself makes no API request.
- Pass `--api-key KEY` to an API command to override the saved key for that invocation. The CLI doesn't read `RELAY_API_KEY` automatically. The shell expands it in the walkthrough.
- `--api-url URL` defaults to `http://localhost:8080`. Pass it on **each** command for another server, even after login. Use HTTPS for a remote server.

### Endpoint management

Start each command with `relay-cli`. Use the ID from `endpoints list`.

| Command | What it does |
| --- | --- |
| `endpoints list` | Show IDs, names, URLs and whether each endpoint is enabled. |
| `endpoints create --url URL` | Register a destination. Optional flags are `--name`, `--secret`, `--max-attempts` (default 5) and `--rate-limit-rps` (default 10). |
| `endpoints update ID` | Supply at least one field. Accepts all create flags plus `--enabled=true` or `--enabled=false`. Fields you omit stay unchanged. |
| `endpoints delete ID` | Confirm with `y` or `yes`, or pass `--yes` to skip the prompt. The server disables the endpoint. It remains listed and can be re-enabled with `update`. |
| `endpoints health ID` | Show attempts, successes, failures and success rate for the last hour, consecutive failures and latest success and failure times. Missing times appear as `-`. |

`--max-attempts` accepts 1–20. `--rate-limit-rps` accepts 1–1000 requests per second or 0 for unlimited. `--secret` configures signing on deliveries **from Relay**. The create result shows whether the endpoint has a secret.

```sh
relay-cli endpoints update "$ENDPOINT_ID" --max-attempts 2 --rate-limit-rps 4
relay-cli endpoints update "$ENDPOINT_ID" --enabled=false
relay-cli endpoints update "$ENDPOINT_ID" --enabled=true
```

### Sending events

`relay-cli events send --source NAME --type TYPE` accepts a JSON object as `--data`, either inline or from a file prefixed with `@`. The default is `{}`. Each invocation generates an idempotency key unless you set `--unique-id`. Reuse that key to retry the same submission.

```sh
relay-cli events send --source shop --type order.paid --data '@order.json' --unique-id shop-43
```

### Listing and replaying events

`relay-cli events list` shows the newest events first. The `STATUS` column is the ingestion status. `--status` filters **delivery** instead.

| Flag | Values |
| --- | --- |
| `--status` | `pending`, `processing`, `delivered`, `failed`, `disabled` or `no_destination` |
| `--limit` | 1–100 events per page, default 50 |
| `--cursor` | Copy the next cursor from the previous page and keep the same filter. |

```sh
relay-cli events list --status failed --limit 5
relay-cli events list --status failed --limit 5 --cursor "$CURSOR"
relay-cli events replay "$EVENT_ID"
```

After fixing the destination, use `events replay` with the failed **event ID**. It reports how many deliveries Relay requeued. Replaying an already delivered event with no failed deliveries returns HTTP 409. Recheck the delivery column to see the outcome.

### Listening for events

`relay-cli listen --forward-to URL` posts the event JSON to a handler you control. It forwards the newest page first, then follows new arrivals across pages. Restarting the listener can send recent events again.

| Flag | Effect |
| --- | --- |
| `--forward-to URL` | Required destination for local POSTs. |
| `--secret KEY` | Sign each forwarded request. This is independent of the endpoint's signing secret. |
| `--interval 2s` | Poll interval, positive and at most 24 hours. Default 2 seconds. |
| `--forward-timeout 10s` | Positive timeout per POST. Default 10 seconds. |
| `--filter-source NAMES` | Comma-separated sources. Empty matches all. |
| `--filter-type TYPES` | Comma-separated event types. Empty matches all. |

```sh
relay-cli listen --forward-to http://127.0.0.1:9090/local --secret "$HOOK_SECRET" \
  --filter-source shop,store --filter-type order.paid --interval 5s
```

Filters run in the CLI. This example accepts `order.paid` from either `shop` or `store`. Unmatched events are skipped. The listener retries a failed POST before advancing. It requires a 2xx response and does not follow redirects. Press Ctrl+C to stop.

Each POST includes `X-Relay-Event-ID` and `X-Relay-Timestamp` (Unix seconds). Use the event ID to recognize duplicates. With `--secret`, the CLI adds `X-Relay-Signature`. Verify the signature against the raw body before parsing JSON, as described in the [signing protocol](webhook-signing.md).

## Shell completion

Put `relay-cli` on PATH first. Run `relay-cli completion SHELL --help` for shell-specific instructions. Each generator also accepts `--no-descriptions`.

### Zsh

Run these lines in the current session or add them to `~/.zshrc`. If your shell already calls `compinit`, use just the last line after it.

```zsh
autoload -Uz compinit
compinit
source <(relay-cli completion zsh)
```

### Bash

Install and load `bash-completion`. Run this line now or add it after the completion setup in `~/.bashrc`.

```bash
source <(relay-cli completion bash)
```

### Fish

Run `relay-cli completion fish | source` for this session. For future sessions, save the generated file.

```fish
mkdir -p ~/.config/fish/completions
relay-cli completion fish > ~/.config/fish/completions/relay-cli.fish
```

### PowerShell

Run this in the current session or add the line to your PowerShell profile (`$PROFILE`).

```powershell
relay-cli completion powershell | Out-String | Invoke-Expression
```

Type `relay-cli endpoints`, add a space and press Tab to check completion.

## Quality checks

From the repository root, run `go test ./cmd/relay-cli`, `go build ./...` and `golangci-lint run --config=.golangci.yml ./...`. See the [contributor guide](../CONTRIBUTING.md#validation) for the full suite and MongoDB setup.
