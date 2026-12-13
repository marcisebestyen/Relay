# Relay
Mini background job orchestration platform

## Local infrastructure

Postgres runs in Docker so the backend can run natively against it.

```sh
cp relay-infrastructure/.env.example relay-infrastructure/.env   # then set POSTGRES_PASSWORD
make infra-up      # start Postgres, wait until healthy
make infra-down    # stop it; data is kept in a named volume
make infra-reset   # DESTRUCTIVE: stop and delete the volume (all local data)
```

Postgres listens on `localhost:5432`. Check health with
`docker inspect -f '{{.State.Health.Status}}' relay-postgres`.
Set `RELAY_DATABASE_URL` in `relay-backend/.env` to
`postgres://<user>:<password>@localhost:5432/<db>?sslmode=disable`.

## Database migrations

SQL migrations live in `relay-backend/migrations/` (Goose, embedded in the binary).
They need `RELAY_DATABASE_URL` set.

```sh
make migrate-up       # apply all pending migrations
make migrate-down     # roll back one migration
make migrate-status   # list migrations and their state
```

## API server

```sh
cd relay-backend && go run ./cmd/relay api   # listens on RELAY_HTTP_ADDR (default :8080)
```

| Route | Response |
|---|---|
| `GET /health` | `200 {"status":"ok"}` (process only, no DB) |
| `GET /ready` | `200 {"status":"ready"}`, or `503` error envelope with `details.failed` when the database ping fails |
| `GET /api/v1/openapi.yaml` | The OpenAPI 3 contract (`application/yaml`) |
| `POST /api/v1/jobs` | Submit a job, see below |
| `GET /api/v1/jobs` | List jobs with filters and cursor pagination, see below |
| `GET /api/v1/jobs/{id}` | `200` job, `400` invalid UUID, `404` unknown ID |
| `GET /api/v1/jobs/{id}/attempts` | Attempt history, see below |
| `GET /api/v1/jobs/{id}/events` | Job event timeline, see below |

Errors use `{"error": {"code", "message", "details"}}`. Every response has an `X-Request-ID` header.
SIGINT/SIGTERM drains in-flight requests for up to `RELAY_SHUTDOWN_TIMEOUT`.

## Workers

Workers run the handlers registered in the binary. A binary with no handlers
refuses to start `worker` and `start`. `cmd/relay` has no handlers yet, so it
can only run `api` and `migrate`. Applications build their own binary with
`pkg/relay/cli.NewRootCommand(registry, info)`.

```sh
relay worker --queues=default,emails --concurrency=4   # flags override RELAY_WORKER_* env
relay start                                            # API and worker in one process, shared pool
```

- Each worker claims one job per free slot, so it never runs more than `--concurrency` handlers at once.
- When no job is eligible, the worker waits `RELAY_WORKER_POLL_INTERVAL` (default `1s`) before it claims again.
- Handlers read their job with `relay.JobInfoFromContext(ctx)` (job ID, attempt number, queue, worker ID).
- A handler panic is recorded as a `panic` failure. The worker keeps running.
- SIGINT/SIGTERM stops claiming. Running jobs get `RELAY_SHUTDOWN_TIMEOUT` to finish. Then their contexts are cancelled, and any that still run are left to lease expiry.

### Lease recovery

`worker` and `start` also run lease recovery every `RELAY_RECOVERY_INTERVAL` (default `15s`). It finds running
jobs whose lease expired, marks the attempt `lost` and clears ownership. The lost attempt counts against the
retry budget (`max_attempts`). With budget left the job goes back to `pending` with a retry backoff. Without it
the job is `failed` with `last_error = "lease expired"`. A job with a cancel request becomes `cancelled`. Any
number of instances can run it at once, and a lease that was renewed in time is never recovered.

Demo: a worker killed mid-job is recovered and finished by another worker.

1. Start a worker with a short lease, for example `RELAY_LEASE_DURATION=10s RELAY_HEARTBEAT_INTERVAL=3s RELAY_RECOVERY_INTERVAL=2s`, and submit a slow job.
2. When the job is `running`, stop the worker with `kill -9 <pid>`.
3. Start a second worker with the same settings. After the lease expires (about 10s) the job shows an `attempt.lost` event and goes back to `pending`.
4. The second worker claims it again and the job completes as attempt 2. See the history with `GET /api/v1/jobs/{id}/events`.

## Security

Relay is built for a trusted network. Do not expose it to the internet without the steps below.

- **API token.** Set `RELAY_API_TOKEN` and every `/api/v1/*` request (including `/api/v1/openapi.yaml`) needs
  `Authorization: Bearer <token>`. A missing or wrong token gets `401 unauthorized` with `WWW-Authenticate: Bearer`.
  With no token set, the API is open. This is meant for local use only, and the server logs `auth disabled`
  (a warning when `RELAY_HTTP_ADDR` is not loopback, for example `:8080`).
- **Exempt routes.** `/health`, `/ready` and `/metrics` never need a token. Protect `/metrics` at the network
  level (firewall, reverse proxy rule).
- **SSE.** `GET /api/v1/events` also accepts `?access_token=<token>`, because browsers' `EventSource` cannot set
  headers. No other route accepts it. The access log records only the request path, never the query.
- **TLS.** Relay serves plain HTTP. Terminate TLS in a reverse proxy; a bearer token over plain HTTP can be sniffed.
- **Token rotation.** Change `RELAY_API_TOKEN` and restart the API. There is one token, no users or roles.

## Submitting a job

```sh
curl -i -X POST localhost:8080/api/v1/jobs \
  -H 'Content-Type: application/json' \
  -d '{"handler":"demo.echo","queue":"default","payload":{"hello":"world"},"scheduled_at":"2030-01-02T03:04:05Z"}'
curl localhost:8080/api/v1/jobs/<id from the Location header>
```

Only `handler` is required. Optional: `payload` (any JSON, default `{}`), `queue` (default `default`),
`name`, `priority` (0-100, default 50), `scheduled_at` (RFC 3339; a past time runs right away),
`max_attempts` (default `RELAY_DEFAULT_MAX_ATTEMPTS`), `timeout_seconds` (default `RELAY_DEFAULT_TIMEOUT`).
Unknown fields are rejected.

| Status | When |
|---|---|
| `201` | Job stored as `pending`; `Location` points at it |
| `400 bad_request` | Body is not a single valid JSON object, or has an unknown field |
| `413 payload_too_large` | Body is larger than `RELAY_MAX_PAYLOAD_BYTES` |
| `422 validation_failed` | A field is invalid; `details` maps field name to message |

Relay does not check at submit time that a handler exists. Workers may register later, so an unknown
handler is accepted and fails when a worker picks it up.

## Listing jobs

```sh
curl 'localhost:8080/api/v1/jobs?status=pending&status=failed&queue=default&limit=20'
curl 'localhost:8080/api/v1/jobs?cursor=<next_cursor from the previous page>&status=pending&status=failed&queue=default&limit=20'
```

Response: `{"items": [...], "next_cursor": "..."}`. `next_cursor` is `null` on the last page. Items are job
summaries: the same fields as `GET /api/v1/jobs/{id}` without `payload`.

| Parameter | Meaning |
|---|---|
| `status`, `queue` | Repeatable. Values of one parameter match with OR |
| `handler` | Exact handler name |
| `created_after`, `created_before` | RFC 3339. `created_after` is inclusive, `created_before` is exclusive |
| `worker_id` | UUID of the worker that claimed the job |
| `id_prefix` | Hex prefix of the job ID, with or without dashes. A full UUID matches exactly |
| `sort` | `-created_at` (default, newest first) or `created_at` |
| `limit` | 1 to 200, default 50 |
| `cursor` | Opaque token from `next_cursor`. Send it with the same filters and `sort` |

Different parameters combine with AND. Ties on `created_at` are ordered by ID, so paging returns every job once.

| Status | When |
|---|---|
| `200` | A page, possibly empty |
| `400 bad_request` | `cursor` was not issued by this API |
| `422 validation_failed` | A parameter is invalid; `details` maps parameter name to message |

## Attempts and events

```sh
curl 'localhost:8080/api/v1/jobs/<id>/attempts?limit=20'
curl 'localhost:8080/api/v1/jobs/<id>/events?cursor=<next_cursor from the previous page>'
```

Both return `{"items": [...], "next_cursor": ...}`. `next_cursor` is `null` on the last page; pass it back as
`cursor` for the next one. Cursors are opaque. `limit` is 1-200 (default 50).

- Attempts are ordered by `attempt_number`. `duration_ms` is derived from `started_at` and `finished_at`
  and is `null` while the attempt is `running`.
- Events are ordered by `created_at`, then `id`. `type` is one of the known values in the spec
  (`job.created`, `attempt.started`, `retry.scheduled`, ...); clients must tolerate new ones.
  `data` is small and never contains the job payload.

| Status | When |
|---|---|
| `200` | A page; an existing job with no attempts or events yet returns `"items": []` |
| `400 bad_request` | Invalid job UUID, non-numeric `limit`, or an invalid `cursor` |
| `404 not_found` | The job does not exist |
| `422 validation_failed` | `limit` is below 1 or above 200; `details.limit` has the message |

## OpenAPI contract

`relay-backend/api/openapi.yaml` is the source of truth (spec-first). Server types and the chi
interface in `relay-backend/internal/api/gen` are generated with `oapi-codegen`; never edit them by hand.
Every new endpoint extends the spec in the same change.

```sh
make generate         # regenerate after editing the spec
make generate-check   # fails if the generated code was out of date
```

## Tests

```sh
make test               # unit tests only
make test-integration   # all tests incl. integration; needs Docker (Testcontainers)
```
