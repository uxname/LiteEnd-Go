# Debugging & diagnostics (backend)

A runbook for reading logs and triaging failures fast — written so a human **or
an AI agent** can go from a symptom to a cause without reverse-engineering the
codebase. Pair it with `internal/graph/errors.go` (error codes) and
[AGENTS.md](../AGENTS.md).

## How logs look

Logs are **structured JSON on stdout** (`log/slog`, see `internal/logger`).
Level via `LOG_LEVEL` (`debug|info|warn|error`, any case, default `info`). Any
other value — `warning`, `trace`, a typo — **stops the boot** with the offending
string in the error, rather than quietly running at `info`. Attributes under a
key in `sensitiveKeys` (`internal/logger/logger.go`) read `[REDACTED]`.

Key log lines (the `msg` field):

| `msg` | When | Notable fields |
|---|---|---|
| `http_request` | every HTTP request | `method`, `path`, `status`, `duration_ms`, `bytes`, `request_id`, `remote` |
| `graphql_operation` | every GraphQL op | `operation`, `type`, `variables` (redacted), `duration_ms`, `errors`, `request_id`, `user_id` |
| `graphql_error` | every GraphQL error | `error` (**never masked**), `code`, `path`, `request_id` |
| `panic_recovered` | HTTP handler panic | `panic`, `stack`, `method`, `path`, `request_id` |
| `graphql_panic` | panic **inside a resolver** (gqlgen recovers these, not the HTTP middleware) | `panic`, `stack`, `request_id` |
| `upload_error` | rejected or failed upload | `status`, `reason` (the client-facing message), `error` (the real cause), `request_id` |
| `db_query_slow` | query over `config.DBSlowQueryThreshold` | `sql`, `duration_ms`, `request_id` |
| `db_query_failed` | query returned an error | `sql`, `duration_ms`, `error`, `request_id` |
| `job_started` / `job_finished` | each background job | `type`, `job_id`, `request_id`, `duration_ms`, `ok` |
| `job_panic` | panic inside a job | `type`, `job_id`, `request_id`, `attempt`, `max_attempts`, `panic`, `stack` |
| `job_failed` | job returned an error | `type`, `job_id`, `request_id`, `attempt`, `max_attempts`, `error` |

**`level=ERROR` is the incident feed**: it selects what is our fault and nothing
else. What each level means:
[CODING_STANDARDS.md → Logs](../.agents/CODING_STANDARDS.md#logs).

**Correlation is the point:** every request-scoped line carries `request_id`
(and `user_id` once authenticated), added by `middleware.ContextLogger` and
`auth` and read via `logger.From(ctx)`. So domain logs (`profile created`,
`files uploaded`, …) tie back to the request that caused them — and so do
background jobs, whose `request_id` is kept in the job's metadata and put back
on the log by the `jobContext` middleware of `internal/queue`.

Text the client chose (path, method, operation name, its own GraphQL errors) is cut to
512 bytes, and any other text but a stack to 4 KB (`internal/logger`), because an error
may quote the request. A `/graphql` body that is not a GraphQL request is logged by its
size alone. Large query variables are logged as a count and a size, and one operation
gets at most ten `graphql_error` lines for the client's own mistakes; the `errors` field
of its `graphql_operation` line has the full count.

Two things are deliberately **not** logged: query arguments (pgx hands them over
untyped, where redaction by key cannot help) and mutation variables (routinely
PII). Both show as `[REDACTED]`.

## The core workflow: from a failed request to its logs

1. A GraphQL error response includes `extensions.requestId` (see
   `internal/graph/errors.go`). Grab it.
2. Filter the logs by that id — you get the whole story of the request: the
   `http_request` access line, the `graphql_operation` line, and any domain
   lines in between.

With more than one copy of the app running, `docker compose logs app` already
interleaves all of them, and `request_id` is what separates the stories again — one
request is served start to finish by one copy, so filtering by the id gives you that
copy's account of it and nothing else. Add `--no-log-prefix` to drop the container
name, or leave it on to see *which* copy answered.

```sh
# dev (app on host): logs go to the terminal running `task start:dev`
task start:dev 2>&1 | grep '"request_id":"<ID>"'

# app in Docker:
docker compose logs -f app | grep '"request_id":"<ID>"'

# pretty-print + filter with jq:
docker compose logs --no-log-prefix app | jq -c 'select(.request_id=="<ID>")'

# only what is our fault (5xx, internal errors, failed jobs/queries):
docker compose logs --no-log-prefix app | jq -c 'select(.level=="ERROR")'

# everything that went wrong, ours and the caller's:
docker compose logs --no-log-prefix app | jq -c 'select(.level=="ERROR" or .level=="WARN")'

# slowest requests first:
docker compose logs --no-log-prefix app | jq -c 'select(.msg=="http_request")' |
  jq -s 'sort_by(-.duration_ms) | .[0:20][]'
```

## Symptom → cause → fix

| Symptom | Likely cause | Fix |
|---|---|---|
| GraphQL `code: UNAUTHENTICATED` (401) | No/invalid token; mock off | In dev set `OIDC_MOCK_ENABLED=true` (non-prod) and send `x-mock-sub`, or pass a valid `Authorization: Bearer …`. Check `OIDC_ISSUER/AUDIENCE/JWKS_URI`. |
| `403` from `/upload`, or GraphQL `code: ACCOUNT_BLOCKED` | The operator blocked this account | `blocked user refused` names the `user_id`; unblock: [.agents/OPERATIONS.md](../.agents/OPERATIONS.md), "Blocking a user" |
| `503` from `/upload`, or GraphQL `code: SERVICE_UNAVAILABLE`, for a signed-in user | The token could not be checked: the identity server or Postgres is down. The user need not sign in again | Look for `jwks refresh failed` (check `OIDC_JWKS_URI`) or `find-or-create profile failed` / `db_query_failed`. On `/upload` with `reason: "Too many uploads in progress"` it is load instead: this copy already holds `config.UploadMaxConcurrent` uploads. |
| GraphQL `code: FORBIDDEN` (403) | Authenticated but lacks the permission | Roles live on the DB profile, **not** the token; `internal/auth/permissions.go` says which role holds what. A `graphql_field_undeclared` ERROR means a field has no line in `internal/graph/access.go`. |
| GraphQL `code: INTERNAL_SERVER_ERROR` (500) | Unhandled domain error / panic | Find the `request_id`; the `graphql_error` line has the **unmasked** message even in production, and `graphql_panic` (resolver) or `panic_recovered` (HTTP handler) has the stack. |
| A request "just hangs" or the app feels slow | A query without an index, or one waiting on a lock | `jq -c 'select(.msg=="db_query_slow")'` — the `sql` and `duration_ms` are on the line, with the `request_id` that caused it. |
| Browser CORS error | Origin not allowed | Add the SPA origin to `CORS_ORIGIN` (comma-separated) and restart. |
| Frontend codegen fails | Backend not running / schema stale | Start backend (`task start:dev`); after schema edits run `task gen` and commit. |
| Migrations fail / schema drift | Local DB in a bad state | `task db:reset` (destroys the local DB, then re-applies migrations). |
| `/readyz` returns 503 | Postgres or Redis unusable — nothing else can cause it | Body names the failing check (`database` / `redis`). Ensure `docker compose up -d db redis`. The `memory` entry in the same body is diagnostics and never the reason for a 503. `/livez` stays 200 through all of this on purpose — it only says the process is alive. |
| `updateProfile` answers `BAD_USER_INPUT`: "avatarUrl must be a file you uploaded" | The key in that link has no `uploads` row naming this profile as its uploader. Three ways to get there: the file really is someone else's; the link was hand-edited; or the upload predates migration `00002`, which added the owner column and left older rows ownerless. The avatar already stored keeps working either way — reads sign what the profile holds. Fix for the third case: upload the image again, or backfill `uploads.uploader_profile_id`. |
| A file link answers **403**, and the app logged nothing | The request never reached the app — the storage refused it. In private mode (`FILE_VISIBILITY`, the default) a link without a signature is exactly this: someone kept the permanent URL, or a client stripped the query. Ask the API for the file again — every read issues a fresh link. If EVERY link 403s, the bucket is closed but the app thinks it is public, or vice versa: `docker compose up -d` re-runs `garage-init`, which sets the bucket to match the variable. |
| A file link answers **400** (`Request has expired` / `SignatureDoesNotMatch`) | Expired: the link outlived `FILE_LINK_TTL_MINUTES` — normal for a page cached longer than that; re-read the profile. Mismatched: something rewrote the request between the browser and the bucket. A signature covers host and path, so a proxy that strips a prefix (`handle_path`) or overrides `Host` breaks every link — compare the LiteStack meta-repo's `scale/Caddyfile`, which deliberately does neither. |
| Upload answers 500; `upload_error` has `error: "read storage region for …"` | The link signer could not reach the storage to learn its region. It asks through `S3_ENDPOINT` (the internal address) on the first upload after a start — so this is `S3_ENDPOINT` pointing somewhere unreachable, or the storage being down, not a problem with `S3_PUBLIC_BASE_URL`. |
| Upload answers 500; `upload_error` has `reason: "Failed to save metadata"` | Read the `error` field on that line — it names the real cause, either the object storage or Postgres | Storage down locally (`task setup` / `task start:dev` start it, but a manual `docker compose stop garage` or a crash leaves it off): `docker compose up -d garage garage-init`. Otherwise check `S3_ENDPOINT` — that is the address **the app** connects to, not the public `S3_PUBLIC_BASE_URL`. Atomicity is per file: the files committed before the failure keep both their object and their row, and the one that failed leaves neither. |
| Upload succeeds but the returned link 404s in the browser | `S3_PUBLIC_BASE_URL` wrong | It must be the prefix **the browser** resolves; the URL is that value + `/` + the object key. In `private` mode it is exactly `<public S3 API address>/<bucket>`; in `public` mode it is the address that serves the bucket (the dev Garage: `http://localhost:3902`, no path). |
| Background job “did nothing” | Job failed/panicked silently | Look for `job_failed` / `job_panic` by `type`/`job_id`; inspect the job in River UI (`:5300`) or `SELECT * FROM river_job WHERE id = <job_id>`. To find the request that enqueued it, filter by the job line's `request_id`. |

## Quick reference

- Liveness: `curl localhost:4000/livez` → `{"status":"ok"}` (process is up; touches
  nothing else — this is what the container HEALTHCHECK probes).
- Readiness: `curl localhost:4000/readyz` → per-dependency status, 503 if one is
  unusable — this is what a reverse proxy should gate traffic on.
- GraphQL IDE: `/playground` (Basic-Auth, dev login `admin`/`admin`).
- Dashboards (Basic-Auth): pgweb `:5100`, RedisInsight `:5200`, River UI `:5300`, Garage Web UI `:5400`.
- Schema (source of truth): `internal/graph/schema.graphqls` (every field documented).

## Going to production: deeper observability (not built in)

This template keeps observability to structured logs + health checks on purpose.
A derived project that needs more connects to the shared observability stack —
inside LiteStack, the meta-repo's `docs/observability/` (meta ADR-0009) describes
the stack and, in `CONNECT.md`, the exact wiring for this backend:

- **Errors** → GlitchTip via `sentry-go`, captured at the error presenter and the
  three panic sites (`graphql_panic`, `panic_recovered`, `job_panic`); DSN-gated, so
  a no-op when unset.
- **Traces and metrics** → OpenObserve via OpenTelemetry (HTTP → resolver → DB/queue;
  the trace context rides in job metadata next to `request_id`).
- **Logs** → OpenObserve, collected from stdout as they are today — no code change.
- **Product events** → Rybbit, sent server-side for signups and other business events.

Outside LiteStack the same list holds with any Sentry-compatible tracker and any
OpenTelemetry backend. **Profiling** (`net/http/pprof` behind admin auth) stays a
separate, on-demand addition.
