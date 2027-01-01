# Architecture & how to add things

Read this before adding a package, a resolver, a query or a route.

## Composition root

`internal/app/Build` wires everything. Both `cmd/server` and the integration tests
use it, so they exercise identical wiring — add new dependencies there. Route
topology lives in `app.mountRoutes`, a single source of truth that the OpenAPI
route-sync test checks.

**No DI framework.** Dependencies are explicit constructor args. Define narrow
interfaces **at the consumer** (`profile.Querier`, `profile.Cache`, `auth.Profiles`,
`resolver.ProfileService`) so packages stay testable with small fakes.

## Layering

Enforced by one gate inside `task check`:

- **go-arch-lint** (`.go-arch-lint.yml` — the source of truth) builds the full
  component graph, catches cross-package method-call/DI edges (deepScan) and import
  cycles. Components: `entrypoint → composition → transport → domain →
  infrastructure`, with `middleware` a component of its own — it may reach domain and
  infrastructure, never the transport layer — plus cross-cutting commons (`config`,
  `logger`, `version`, `httperr`, `clientip`) that any layer may import.

When you add an `internal/*` package, place it in the right component in
`.go-arch-lint.yml`. A wrong-direction import is fixed by moving the code:
[AGENTS.md → Guardrails](../AGENTS.md#guardrails).

> **Known gap, don't mistake green for clean.** The current rules allow
> `transport → infrastructure` and `domain → infrastructure`, and `sqlc.Profile`
> serves as the domain model, leaking into `resolver.ProfileService`. So a resolver
> *can* run SQL past the domain and the gate stays green. Tightening the rule
> requires introducing a real domain model plus mapping first — a known and
> deliberate trade-off, not an oversight.

## Auth

The authenticated user lives in `context.Context` (`auth.WithUser` /
`auth.UserFromContext`). **Roles come from the DB profile, not the token.**

GraphQL is closed by default ([ADR-0008](../docs/adr/0008-permissions-in-code-and-graphql-closed-by-default.md)):

- **A new Query, Mutation or Subscription field** gets a line in `fieldAccess`
  (`internal/graph/access.go`): `public`, `signedIn` or `needs(auth.Permission…)`.
  Without it the field is refused and `task test` fails. Do not repeat that check in
  the resolver; `auth.Require(ctx)` there only tells you who is calling.
- **A new permission** is a constant and a line in `permissionRoles`
  (`internal/auth/permissions.go`) plus a value of the GraphQL `Permission` enum.
- **A new role** is a migration with `ALTER TYPE profile_role ADD VALUE` (the value
  cannot be used in that same migration), the GraphQL `ProfileRole` enum and its
  lines in `permissionRoles`.
- **"The owner, or a permission"** is the resolver's job, after the table let a signed-in
  caller through: `obj.OwnerID == user.ID` or `auth.RequirePermission(ctx, p)`.
- **A nested field** is not in the table: if it needs more than the root fields that
  reach it, it checks itself.
- **REST** routes use `RequireAuth` and, if needed, `auth.RequirePermission`.

## Errors

- Wrap errors from other packages with context (`fmt.Errorf("…: %w", err)`) —
  `wrapcheck` requires wrapping third-party errors.
- Use sentinel errors for expected outcomes (`profile.ErrProfileNotFound`,
  `upload.ErrDisallowedMime`) instead of returning `nil, nil`.
- A resolver turns an expected domain error into a client error itself: add its line
  to `refusal` (`internal/graph/resolver/profile_list.go`) and `return nil, refusal(err)`.
  The message is the sentinel's or a literal, never `err.Error()`, which carries the
  wrapping of the layers below. Anything that reaches the presenter without a code is logged as our fault and
  answered as a 500.
- GraphQL errors are shaped by `internal/graph/errors.go` (adds `code`,
  `statusCode`, `requestId`). REST errors go through `internal/httperr` — that is
  the single envelope (`statusCode`, `message`, `requestId`), don't hand-roll
  `http.Error`.
- An outage is not a refusal: `auth.ErrUnavailable` (identity server or database down)
  reaches the client as 503 / `SERVICE_UNAVAILABLE`, never as "not signed in".

## Logging

In request scope log via `logger.From(ctx)` (carries `request_id` + `user_id`, set
by `middleware.ContextLogger` and `auth`). Background jobs get the same treatment
from the `jobContext` middleware of `internal/queue` (`type`, `job_id`, and the
`request_id` that enqueued the job, carried in the job's metadata). For lifecycle code use the injected
`*slog.Logger`.

**Panics are recovered in two different places.** `middleware.Recoverer` catches
HTTP handler panics; a panic inside a *resolver* is caught by gqlgen and goes through
`graph.recoverPanic`. Keep that custom recover in place — gqlgen's default prints raw
text to stderr.

The rules for what a log line says — level, redaction, one line per failure,
correlation:
[CODING_STANDARDS.md → Logs](./CODING_STANDARDS.md#logs).

To read logs and triage failures: [../docs/DEBUGGING.md](../docs/DEBUGGING.md).

## Subscriptions are a notification, not a delivery guarantee

`internal/profile/pubsub.go` fans profile events out over Redis pub/sub, so a
subscriber connected to **any** copy of the backend hears an event published by
**any other** copy. What it does not do — and what Redis pub/sub cannot do — is
promise the event arrives.

- **A GraphQL subscription carries no delivery guarantee.** It says "something
  changed, come and look", nothing more. There is no queue behind it, no
  acknowledgement, no replay.
- **A subscriber that was disconnected at the moment of the event misses it, and
  that is fine**: reconnecting and refetching gives it the current state, which
  is the same state the missed event announced. Design the client so a refetch
  is always enough — never accumulate UI state from a stream of events.
- **An event that must not be lost is not a subscription's job.** Put it on the
  River job queue (`internal/queue`), which keeps it in Postgres, retries, and
  survives a restart of the process that was supposed to handle it. Sending an
  email, charging a card, syncing an external system: queue, not subscription.
  Enqueue it in the same transaction as the data it belongs to, and neither exists
  without the other. A job may still run **twice**, so its handler must tolerate a
  repeat.
- **An event goes to the channel of the one who should hear it.** Profile events
  are published to `profile:updated:<profile id>`, and a subscription listens to
  its owner's channel only. One shared channel means Redis delivers every event
  to every subscriber and the application decodes each just to drop it — name the
  channel after the recipient instead of filtering after delivery. Each process
  holds **one** Redis subscription (`PSUBSCRIBE profile:updated:*`) and fans events
  out to its own sockets; never open one per subscriber
  ([ADR-0004](../docs/adr/0004-websocket-is-budgeted-like-http.md)).
- **The per-socket cap needs nothing from a new subscription**: `limitSubscriptions`
  in `internal/graph/handler.go` counts every subscription operation.

## Background jobs

`internal/queue` runs jobs on [River](https://riverqueue.com/docs): a job is a row of
`river_job` in Postgres. A job runs **at least once**, so a handler must tolerate a repeat.

**A new job**: an args type with `Kind()` and a worker, registered in `queue.New`. Copy
`TestJobArgs` and its worker (`queue.go`).

- The request id and the job log lines come from the middleware: nothing to add to the args.
- The args are stored and shown in River UI: no secrets in them.
- **Data plus job**: write both in one `db.InTx` and enqueue with `InsertTx`
  (`welcome.go`). Neither then exists without the other.
- **Time limit**: a job's `ctx` is cancelled after `jobTimeout` (1 min). Longer work sets
  its own, and nothing else changes:

  ```go
  func (*reportWorker) Timeout(*river.Job[ReportArgs]) time.Duration { return 20 * time.Minute }
  ```

- Handlers respect `ctx` (no uncancellable sleeps) and return its error. On shutdown a
  job gets 8 s, then the cancel; it runs again without losing an attempt.
- **A lost process** (crash, kill) leaves its job `running`. It is retried after
  `RescueAfter` (the default timeout + 30 s), or after the worker's own `Timeout` if that
  is longer. The crash costs one attempt.
- Handlers use the queue's own database pool (`own` in `queue.New`), not the requests'.
- A domain package that enqueues declares the narrow interface it needs
  (`type Enqueuer interface { … }`); `internal/app` wires it to the queue.

**A scheduled job**: copy `periodic.go`: args, worker, and in `queue.New` one
`river.AddWorker` line and one `scheduled(period, Args{})` entry in `PeriodicJobs`.

- **Once per slot across copies.** Only the elected leader enqueues, and the unique key
  per period covers a change of leader.
- **A missed slot stays missed.** The schedule lives in the leader's memory: if no copy is
  up, or the leader changes, at the moment of the slot, that run does not happen and
  nothing records it. Durable schedules are River Pro, which the template does not use.
  So make the job do "everything due until now", not "the work of this hour": the next
  run then covers the gap. Do not set `RunOnStart` to catch up: finished rows are deleted
  after a minute, so every deploy would run the job again.
- **Time zone: UTC.** Slots are multiples of the period counted in UTC: `time.Hour` fires
  on the hour, `24 * time.Hour` at 00:00 UTC. A time of day elsewhere ("03:00 in Berlin")
  needs a cron schedule: add `github.com/robfig/cron/v3`, pass
  `cron.ParseStandard("CRON_TZ=Europe/Berlin 0 3 * * *")` to `river.NewPeriodicJob`, and
  set `ByPeriod` to an hour, shorter than the gap between two runs.
- **Tests**: call the worker's `Work` directly; check the schedule's `Next` on fixed
  times; `TestPeriodicJob_RunsOncePerSlot` (`test/queue_test.go`) runs two copies with a
  one-second period.

**Upgrading River**: if `TestRiverMigrationsAreUpToDate` fails, run
`task migration:river version=<n>` for each new version and commit the files. Never edit
them. Do not use River's own `migrate-up`: goose owns the schema.

## How to add things

- **A GraphQL field** → edit `internal/graph/schema.graphqls` (give every new type,
  field, enum value and input a `"description"` — the schema is self-documenting and
  the descriptions surface in the playground and to agents) → `task gen` →
  implement the resolver stub in `internal/graph/resolver/`.
- **A list field** (a set of entities that grows, not a fixed enum or scalar array
  such as `Profile.roles`) → paged, never unbounded
  ([ADR-0009](../docs/adr/0009-lists-are-cursor-or-numbered-pages.md)). Pick by what the
  screen needs:

  | | `things(first, after)`: cursor | `thingPage(page, pageSize)`: numbered |
  |---|---|---|
  | For | feeds, "load more", anything that grows while read | admin tables: a total, "go to page 7" |
  | Rows added while paging | nothing skipped or repeated | pages shift: rows repeat or go missing |
  | Cost | the same for every page | reads and discards every earlier row, plus a `count(*)` |

  A total is a `count(*)` over every matching row, on every page request: cheap up to
  some 100k rows, then slow. Past that, drop the total (use the cursor) or cache it.
  One list may offer both, as profiles do; add only the one a screen asks for.

  "By creation date" sorts by `id`, given out in creation order, so it needs no index
  or cursor key of its own. A row imported with an older `created_at` keeps the place
  of its `id`.

  **Copy the profiles list**, one piece per layer:
  1. `db/queries/profile_list.sql`: ascending and descending, ordered by
     `(sort_key, id)`; the count repeats the filters.
  2. `internal/profile/admin.go`: `ListParams`, `Filter`, and the search text escaped
     for `ILIKE`.
  3. `internal/graph/schema.graphqls`: sort fields are an enum (no column name ever
     comes from the client), a filter input, the connection and/or page types.
  4. `internal/graph/resolver/paging.go` is shared, use it as it is: `limitPage`
     (default 20, 1 to 100, else `BAD_USER_INPUT`), `pageNumber`, `cursor`, `cutPage`.
     The resolvers to copy are `Profiles` and `ProfilePage`.
  5. A line per field in `internal/graph/access.go`.
  6. Tests: `internal/graph/resolver/lists_test.go` (limits, cursor) and
     `test/lists_test.go` (no gaps or repeats with equal sort keys, literal search).

  Give a list of people its own type with only what the screen shows (`AdminProfile`),
  not the full entity. The search variable must be named `search`: the operation log
  redacts that key.
- **A DB query** → add it to `db/queries/*.sql` with a `-- name:` annotation →
  `task gen` → use `database.Queries.<Name>`.
- **A new enum/array column** → add a migration; if it's an enum, register its type
  in `internal/db/enums.go` so pgx can decode arrays.
- **A background or scheduled job** → [Background jobs](#background-jobs).
- **An external service** (server code calling someone's API) → copy `billing` from
  `internal/httpclient/example_test.go` into a package of its own: the consumer declares
  the interface, `internal/app` builds one client per service, URL and key come from config.
  Never `http.Get` or your own `http.Client`; no GraphQL field or request takes the URL.
  `Path` is logged, so no secrets or personal data in it. A write gets an `IdempotencyKey`
  only if the service honours it. `TrustedHosts` is for a service in your own network.
  The request id is forwarded from the context, in a request and in a job handler alike.
  Why: [ADR-0007](../docs/adr/0007-external-calls-go-through-one-client.md).
- **An env variable** → `internal/config/config.go` → `.env.example` → `environment:` of
  **both** compose files (`TestEnvIsWiredEverywhere` fails otherwise). A required one gets
  `:?` in the prod compose and a dummy in `task compose:check`. If the frontend or the
  deployment must agree on it, also the meta-repo's `docs/ENV-CONTRACT.md`,
  `docs/DEPLOY.md` and `scripts/doctor.sh`.
- **A REST route** → add it in `mountRoutes` (`internal/app/app.go`) **and** document
  it in `internal/devtools/openapi.yaml`. `TestOpenAPISpecMatchesRoutes` fails if the
  route and the spec drift apart (or methods mismatch); a non-REST/dev route goes in
  that test's `devRoutes` allowlist.
- **A translation** → add the key to both `internal/i18n/locales/en.json` and
  `ru.json` (go-i18n format, `{{.placeholder}}`).
- **A migration** → `task migration:create name=…` (goose format under
  `db/migrations/`). Forward-only and embedded: they run programmatically at
  startup, so don't rely on a goose CLI in production.
  **The previous release must work on the new schema**: old copies still serve while
  the first new one migrates, and rolling the image back does not roll the schema
  back. So add first (nullable or with a default), and rename or drop only in the
  next release, once nothing running reads the old column. `/readyz` does not see
  such a break: it only pings.
