# hookrelay

[![CI](https://github.com/martonbarni-a11y/hookrelay/actions/workflows/ci.yml/badge.svg)](https://github.com/martonbarni-a11y/hookrelay/actions/workflows/ci.yml)
![Go 1.23](https://img.shields.io/badge/go-1.23-00ADD8)
![PostgreSQL 16](https://img.shields.io/badge/postgres-16-336791)
![License: MIT](https://img.shields.io/badge/license-MIT-green)

**A webhook delivery service written in Go.** Your app publishes an event with one API call. hookrelay stores it, sends it to every subscribed endpoint with an HMAC signature, and retries failures with exponential backoff until they succeed or run out of attempts.

It's the kind of system that Stripe, GitHub and Shopify run internally to send webhooks, kept small enough to read in one sitting.

**[Live landing page](https://martonbarni-a11y.github.io/hookrelay/)** · [Dashboard (sample data)](https://martonbarni-a11y.github.io/hookrelay/dashboard.html)

[![hookrelay landing page: an event travels from your app through hookrelay to four subscriber endpoints](docs/landing.png)](https://martonbarni-a11y.github.io/hookrelay/)

<details>
<summary>Dashboard screenshot</summary>

![hookrelay dashboard: totals by delivery status, subscribers, a test-event form, and recent events with per-endpoint delivery status](docs/dashboard.png)

</details>

---

## Features

- **REST API** for subscribers (endpoints) and events, with API-key auth
- **Fan-out in one transaction**: an event and all of its deliveries commit together
- **PostgreSQL as the work queue**: workers claim jobs with `FOR UPDATE SKIP LOCKED`, so you can run several instances safely
- **Crash-safe leases**: if a worker dies mid-delivery, the job becomes claimable again after its lease expires
- **Exponential backoff with jitter**: 5s, 10s, 20s … capped at 1 hour, 10 attempts by default
- **Signed requests**: `Hookrelay-Signature: t=<unix>,v1=<hmac-sha256>` with replay protection
- **Graceful shutdown**: on SIGTERM it stops taking work and lets in-flight deliveries finish
- **Landing page and live dashboard** embedded in the binary (`embed`)
- **Contract-tested storage**: the same test suite runs against the in-memory store and real PostgreSQL in CI
- **One external dependency** ([pgx](https://github.com/jackc/pgx)); routing, logging and HTTP use the standard library

## Architecture

```mermaid
flowchart LR
    App[Your app] -- "POST /v1/events" --> API
    subgraph hookrelay
        API[HTTP API] -- "event + deliveries<br/>(one transaction)" --> DB[(PostgreSQL)]
        API -. "Notify()" .-> W
        W[Worker pool] -- "claim due rows<br/>FOR UPDATE SKIP LOCKED" --> DB
        W -- "record attempt,<br/>schedule retry" --> DB
    end
    W -- "signed POST" --> E1[billing.acme.dev]
    W -- "signed POST" --> E2[crm.northwind.io]
    W -- "signed POST" --> E3[…]
```

**Lifecycle of a delivery**

```mermaid
stateDiagram-v2
    [*] --> pending: event published
    pending --> pending: non-2xx or network error, retry after backoff
    pending --> succeeded: 2xx response
    pending --> failed: attempt 10 fails
    succeeded --> [*]
    failed --> [*]
```

## Quick start

### With Docker (recommended)

```bash
docker compose up --build
```

This starts PostgreSQL, hookrelay on <http://localhost:8080>, and a demo receiver on port 9000 that verifies signatures and fails 30% of requests on purpose so you can watch retries.

Register the receiver and publish an event:

```bash
curl -X POST localhost:8080/v1/endpoints \
  -H "Authorization: Bearer dev-key" \
  -d '{"url":"http://receiver:9000/webhook","secret":"whsec_demo_change_me"}'

curl -X POST localhost:8080/v1/events \
  -H "Authorization: Bearer dev-key" \
  -d '{"type":"order.paid","payload":{"order_id":1042,"total":"59.00"}}'
```

Then open the dashboard at <http://localhost:8080/dashboard> and enter `dev-key`. (`make demo` does both calls and publishes five events.)

### Without Docker

Requires Go 1.23+. With no database URL, hookrelay uses an in-memory store:

```bash
HOOKRELAY_API_KEY=dev-key go run ./cmd/hookrelay
```

## API

All `/v1` routes need `Authorization: Bearer <HOOKRELAY_API_KEY>`. Errors are JSON: `{"error": "…"}`.

| Method | Path | Description |
| --- | --- | --- |
| `POST` | `/v1/endpoints` | Subscribe a URL. Body: `url`, optional `event_types` (empty or `"*"` = all), optional `secret`. Returns the secret **once**. |
| `GET` | `/v1/endpoints` | List subscribers (secrets omitted). |
| `GET` | `/v1/endpoints/{id}` | Get one subscriber. |
| `DELETE` | `/v1/endpoints/{id}` | Remove a subscriber and its deliveries. |
| `POST` | `/v1/events` | Publish. Body: `type`, `payload` (any JSON). Responds `202` with the queued deliveries. |
| `GET` | `/v1/events?limit=20` | Recent events, newest first, each with its deliveries. |
| `GET` | `/v1/events/{id}` | One event and its deliveries. |
| `GET` | `/v1/stats` | Counts of endpoints, events and deliveries by status. |
| `GET` | `/healthz` | Liveness check. No key needed. |

### Requests your endpoint receives

```http
POST /webhook HTTP/1.1
Content-Type: application/json
Hookrelay-Event-Id: evt_9c2e41f07a3b5d18e6c0f2a4
Hookrelay-Event-Type: order.paid
Hookrelay-Delivery-Id: dlv_7be09d…
Hookrelay-Signature: t=1763553871,v1=6f1d0c8e…

{"order_id":1042,"total":"59.00"}
```

Respond with any `2xx` to acknowledge. Verify the signature before trusting the body. In Go:

```go
err := signature.Verify(secret, r.Header.Get(signature.Header), body, 5*time.Minute, time.Now())
```

In any other language: compute `HMAC-SHA256(secret, "<t>.<raw body>")`, hex-encode it, compare it to `v1` in constant time, and reject timestamps older than a few minutes. [`cmd/receiver`](cmd/receiver/main.go) is a complete example.

## Configuration

| Variable | Default | Meaning |
| --- | --- | --- |
| `HOOKRELAY_ADDR` | `:8080` | Listen address |
| `HOOKRELAY_DATABASE_URL` | *(empty)* | PostgreSQL URL. Empty uses the in-memory store. |
| `HOOKRELAY_API_KEY` | *(generated)* | API key. If empty, a temporary one is generated and logged. |
| `HOOKRELAY_WORKERS` | `8` | Concurrent deliveries |
| `HOOKRELAY_MAX_ATTEMPTS` | `10` | Attempts before a delivery is marked failed |
| `HOOKRELAY_RETRY_BASE` | `5s` | First retry delay (doubles each time) |
| `HOOKRELAY_RETRY_MAX` | `1h` | Cap on the retry delay |
| `HOOKRELAY_POLL_INTERVAL` | `1s` | How often idle workers check for due work |
| `HOOKRELAY_REQUEST_TIMEOUT` | `10s` | Timeout for each delivery request |
| `HOOKRELAY_LOG_FORMAT` | `json` | `json` or `text` |

## Design decisions

**PostgreSQL as the queue instead of Redis or Kafka.** Events and their deliveries have to be written together. If the event is saved but its deliveries aren't, subscribers silently miss it. Keeping the queue in the same database makes that a single transaction, with no dual-write problem and one less system to run. `SELECT … FOR UPDATE SKIP LOCKED` lets many workers pull from the same table without blocking each other or taking the same row. The trade-off is throughput: one Postgres table won't reach the volume a dedicated log like Kafka handles. If it ever had to, I'd move the queue there and keep Postgres for state.

**Leases instead of a "processing" status.** Claiming a row moves its `next_attempt_at` two minutes into the future. A worker that crashes mid-send never records a result, so the row simply becomes due again when the lease runs out. Nothing has to detect dead workers or reset stuck rows.

**At-least-once delivery.** A delivery can succeed on the receiver's side while the response is lost (a timeout, or a crash before the result is recorded). hookrelay will then send it again. Exactly-once delivery over HTTP isn't possible, so every request carries a stable `Hookrelay-Event-Id` that receivers use to drop duplicates. This is the same contract Stripe and GitHub offer.

**Exponential backoff with "equal jitter".** The delay doubles each attempt, so a struggling endpoint gets room to recover. Jitter (a random wait between half and all of the nominal delay) stops thousands of deliveries that failed during the same outage from retrying in the same second and knocking the endpoint over again.

**Signatures cover the timestamp.** The HMAC covers `"<timestamp>.<body>"`, so an attacker can't take a captured request and replay it later with a fresh timestamp. Receivers reject timestamps outside a 5-minute window, and comparisons are constant-time.

**In-flight deliveries survive shutdown.** Workers send with a context that isn't cancelled on SIGTERM (`context.WithoutCancel`), bounded by the request timeout. Cutting requests off would turn deliveries that were about to succeed into needless retries.

**Redirects are not followed.** A 3xx counts as a failed attempt, so a delivery only ever goes to the URL the subscriber registered.

**One store interface, two implementations, one test suite.** [`storetest`](internal/store/storetest/storetest.go) is a contract suite run against both the in-memory store and PostgreSQL, including a concurrency test that checks no delivery is claimed twice. Unit tests stay fast, and the SQL is still tested for real in CI.

## Testing

```bash
go test -race ./...                         # unit tests + in-memory store suite
docker compose up -d db
HOOKRELAY_TEST_DATABASE_URL="postgres://hookrelay:hookrelay@localhost:5432/hookrelay?sslmode=disable" \
  go test -race ./...                       # also runs the suite against PostgreSQL
```

CI runs formatting, `go vet`, and the full suite (including PostgreSQL) with the race detector on every push, and checks that the Docker image builds.

## Project layout

```
cmd/
  hookrelay/      main: config, wiring, graceful shutdown
  receiver/       example consumer that verifies signatures
internal/
  api/            HTTP handlers, auth, validation, middleware
  config/         environment variable parsing
  delivery/       worker pool, HTTP sending, backoff
  signature/      HMAC signing and verification
  store/          data model, Store interface, Postgres + in-memory
    migrations/   SQL migrations, embedded and applied at startup
    storetest/    contract test suite for any Store
web/              landing page and dashboard, embedded in the binary
```

## What I'd add next

- **SSRF protection**: refuse endpoint URLs that resolve to private or loopback addresses (allowed today so the local demo works).
- **Per-endpoint circuit breaker**: pause an endpoint after repeated failures instead of retrying every delivery separately.
- **Attempt history table**: keep every attempt's status, latency and response snippet rather than only the last one.
- **Prometheus metrics**: delivery latency, queue depth, and success rate per endpoint.
- **Secret rotation**: the verifier already accepts several `v1` signatures. The API needs a way to add a second secret.
- **Manual replay**: an endpoint to re-queue failed deliveries.

## License

MIT
