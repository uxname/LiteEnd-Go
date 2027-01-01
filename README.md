# LiteEnd-Go

A small, fast, ready-for-production backend starter written in Go. It speaks the
same GraphQL API as the original TypeScript **LiteEnd**, so an existing frontend
keeps working without changes.

New to the project? Jump to [New here? Read this first](#new-here-read-this-first)
for the 5-minute orientation before anything else.

## TL;DR

- **What you get:** a GraphQL + REST backend with login (OIDC/JWT), user
  profiles, file uploads, background jobs, translations (en/ru), and health
  checks.
- **Main tools:** Go 1.27.5 · [chi](https://github.com/go-chi/chi) (router) ·
  [gqlgen](https://gqlgen.com) (GraphQL) · [pgx](https://github.com/jackc/pgx) +
  [sqlc](https://sqlc.dev) (Postgres) · [goose](https://github.com/pressly/goose)
  (migrations) · [River](https://riverqueue.com) (jobs, in Postgres) ·
  `slog` (logs) · go-i18n (translations).

---

**To run the project, pick one path:**

### Path A — App on host, DB in Docker (recommended for development)
Requires [Go 1.27.5+](https://go.dev/dl), Docker, and `task` (or `go-task` on Arch).

```bash
task setup       # one-time: copy .env, hooks, codegen, start DB
task start:dev   # hot-reload dev server — rebuilds on every .go change
```

Verify: <http://localhost:4000/readyz> → `{"status":"ok", ...}`

### Path B — Everything in Docker (needs only Docker, no Go required)
```bash
cp .env.example .env
docker compose up --build
```

Then open <http://localhost:4000/playground> (login: `admin` / `admin`).

---

- **Two stacks on one machine** (a second checkout or git worktree, e.g. for parallel
  agents): give the second one its own compose project name and host ports in its
  `.env` — see the block at the top of `.env.example`.
- **Dev login is mocked by default** (`OIDC_MOCK_ENABLED=true`) — no real token
  needed: you act as one built-in user with `USER` and `ADMIN`. To act as somebody
  else: [How you log in](#how-you-log-in-dev-vs-real).
- **On Arch Linux:** the `task` runner is the `go-task` package. Run `go-task`
  wherever this file says `task`.
- **The schema updates itself.** The app applies its own migrations at startup
  (`internal/app/app.go`), on either path; `task db:migrate` is for doing it by hand.

## New here? Read this first

**What problem does this solve?** It's a starter kit, not a finished app. It
already wires up the boring-but-essential parts of a backend (database, login,
logging, jobs, file uploads) so you can spend your time on *your*
features instead of plumbing.

**What should I already know?** Basic Go, what an HTTP API is, and how to use a
terminal. You do **not** need to know GraphQL, OIDC, or code generation up front
— the mini-glossary below covers what matters, and you'll pick up the rest by
following the [walkthrough](#your-first-change-a-walkthrough).

**Mini-glossary** (the words you'll keep seeing):

| Term | In one sentence |
|---|---|
| **GraphQL** | An API style where the client asks for exactly the fields it wants in one request. Our API "shape" is defined in `internal/graph/schema.graphqls`. |
| **Resolver** | The Go function that produces the data for a GraphQL field. You write these by hand in `internal/graph/resolver/`. |
| **Code generation (codegen)** | Tools read a definition file and write Go code for you. We generate GraphQL plumbing from the schema (gqlgen) and type-safe DB code from SQL (sqlc). **Never edit generated files by hand** — change the source and re-run `task gen`. |
| **Migration** | A versioned SQL file that changes the database structure (e.g. add a table). They run automatically on startup. |
| **OIDC / JWT** | The login standard. In dev it's faked, so you don't need a real login server to start. |
| **Resolver vs generated** | You edit: the schema, SQL queries, and resolver bodies. The machine owns: everything under `generated/`, `model/models_gen.go`, and `db/sqlc/`. |

**How a request flows** (the big picture):

```
HTTP request
   → chi router + middleware   (internal/server, internal/middleware)
   → auth: who is this user?    (internal/auth — reads the token / mock)
   → GraphQL handler            (internal/graph)
   → a resolver                 (internal/graph/resolver — your code)
   → a service                  (e.g. internal/profile — business logic)
   → the database / cache       (internal/db via sqlc, internal/redis)
```

Read [AGENTS.md](AGENTS.md) once you want the deeper "why" behind the rules.

## What's inside

| Area | What it does |
|---|---|
| GraphQL | `me`, `updateProfile`, `addTestJob`, admin-only `debug`/`echo`/`testTranslation`, and a `profileUpdated` live subscription (WebSocket) |
| REST | `POST /upload` (login required, images only, ≤5 MB, ≤10 files; the file goes to object storage and you get a link back, signed and short-lived by default), plus the probes `GET /livez` and `GET /readyz` |
| Login | OIDC/JWT checked against the provider's keys (JWKS); creates a profile on first login; roles come from the database; dev mock mode |
| Jobs | River: a "test" job with retries and de-duplication, a welcome job written in one transaction with the new profile, an hourly periodic job (dashboard: River UI) |
| Translations | en/ru, chosen by the `Accept-Language` header, English as fallback |
| Logs | structured JSON logs that hide secrets and include a request id |

## Before you start

- **Go 1.27.5+** and **Task** (on Arch: the `go-task` package) — for Path A, the app
  on your host. Path B, everything in Docker, needs neither.
- **Docker** — for both paths, and for the integration tests.

## Your first change (a walkthrough)

Let's add a `version` field to the API so a client can ask the server which build
it's running. This shows the **schema → generate → resolve** loop you'll use for
almost every change.

1. **Describe it in the schema.** Open `internal/graph/schema.graphqls` and add a
   field to `Query` (always give it a description string — the schema is meant to
   be self-documenting):

   ```graphql
   type Query {
     # ...existing fields...

     "The running server build version"
     version: String!
   }
   ```

2. **Generate the plumbing.** Run:

   ```bash
   task gen
   ```

   gqlgen writes a new resolver stub for `version` and updates the generated
   files. (`task gen` also formats the output and never touches your hand-written
   resolver bodies.)

3. **Fill in the resolver.** Open the new stub in
   `internal/graph/resolver/` and return a value — the existing `Debug` resolver
   shows how to read app info. Build it to be sure it compiles:

   ```bash
   go build ./...
   ```

4. **Try it.** `task start:dev`, then in the playground run `query { version }`.

5. **Check before committing.** `task check` runs the same gate the
   `pre-commit` hook does (codegen freshness, tidy, lint, arch, deadcode, secrets).

The same loop applies to the database: edit a query in `db/queries/*.sql`, run
`task gen`, then call the generated `database.Queries.<Name>` from a service.

## Everyday commands

Run `task --list` to see them all. The ones you'll use most:

| Command | What it does |
|---|---|
| `task setup` | First-time setup (env, hooks, codegen, DB) |
| `task start:dev` | Run the app with auto-reload (wgo, hot-reload) |
| `task start:prod` | Run the app without hot-reload |
| `task gen` | Regenerate code (after editing SQL or the GraphQL schema) |
| `task check` | Full project gate — codegen, tidy, lint, arch, deadcode, secrets (runs on `pre-commit`) |
| `task test` | Run fast unit tests |
| `task test:all` | Run every test — unit + integration (needs Docker) |
| `task test:cov` | Every test plus the coverage floors — this is what runs on `pre-push` |
| `task test:integration` | Run only the full tests against real Postgres + Redis (needs Docker) |
| `task lint` | Check code style and quality |
| `task fmt` | Auto-format the code |
| `task vuln` | Check dependencies for known security problems |
| `task db:migrate` | Apply database migrations |
| `task migration:create name=add_x` | Create a new migration file |
| `task db:reset` | Wipe and recreate the dev database |

## How you log in (dev vs real)

- **Dev (default):** `OIDC_MOCK_ENABLED=true`. You're automatically a fake user
  with `USER` and `ADMIN` roles (stored on its profile) — no token needed. Header `x-mock-sub: alice` makes you
  another person **only if that profile exists**; otherwise you silently stay the
  default admin. Create it once (role `USER`), e.g. in pgweb:
  `INSERT INTO profiles (oidc_sub) VALUES ('alice');`
- **Real:** set `OIDC_MOCK_ENABLED=false` and point `OIDC_ISSUER`,
  `OIDC_AUDIENCE`, and `OIDC_JWKS_URI` at your provider (e.g. Logto). The app then
  checks the JWT the frontend sends. See `.env.example` for a worked example.

## Settings

All settings come from environment variables (see `.env.example`). The important ones:

| Variable | Meaning |
|---|---|
| `PORT` | which port the app listens on (default 4000) |
| `NODE_ENV` | **set it to exactly `production` in production.** That one value refuses `OIDC_MOCK_ENABLED`, requires a non-empty `CORS_ORIGIN`, and turns off GraphQL introspection and internal error messages. Default `development`; anything but `development`, `test` or `production` stops the boot, so run staging as `production` |
| `CORS_ORIGIN` | comma-separated list of allowed frontend origins — gates **both** HTTP CORS and the GraphQL WebSocket handshake |
| `DATABASE_*` | Postgres connection |
| `REDIS_*` | Redis connection |
| `OIDC_*` | login / token checking |
| `OIDC_MOCK_ENABLED` | dev-only login bypass (refused in production) |
| `ADMIN_USER` / `ADMIN_PASSWORD` | login for the dashboards and dev pages |
| `S3_ENDPOINT` | where **the app** reaches the object storage, from inside the network |
| `S3_PUBLIC_BASE_URL` | where **the browser** downloads files from — a file's URL is this plus `/` plus its object key. Its shape depends on `FILE_VISIBILITY`: see `.env.example` |
| `S3_ACCESS_KEY_ID` / `S3_SECRET_ACCESS_KEY` / `S3_BUCKET` / `S3_USE_SSL` | the rest of the storage credentials (`S3_BUCKET` defaults to `uploads`; set `S3_USE_SSL=true` only when the endpoint is https) |
| `DB_POOL_MAX` | database connections **one copy** may open for requests (default 10; jobs add 5) — see below |
| `TRUSTED_PROXY_HOPS` | how many reverse proxies stand in front of the app (default 1) — see below |

Both of the last two need a value that matches how you deploy. The sizing rules, and
what goes wrong at each end of the range, are in
[`.agents/OPERATIONS.md`](./.agents/OPERATIONS.md); the meta-repo's `docs/DEPLOY.md`
walks the deployment itself.

## The API

- **GraphQL:** `POST /graphql`. Try it in the playground at `/playground`.
  Live updates use a WebSocket on the same URL (`graphql-transport-ws`).
- **REST docs:** Scalar API reference at `/docs` (the spec file is at `/openapi.yaml`).
- **Jobs dashboard:** River UI (its own container, port `:5300`).
- **Storage browser:** Garage Web UI (its own container, port `:5400`).

## Finding your way around the code

### The layout

```
cmd/         entry points: server
internal/
  app/        wires everything together (used by main and by tests)
  config/     reads settings from the environment
  server/     the chi router + middleware
  middleware/ request id, recovery, real IP, rate limit, security headers
  auth/       OIDC/JWT checking, login middleware, roles, mock mode
  db/         Postgres pool, migrations, generated SQL (sqlc)
  redis/      Redis client, cache, pub/sub
  profile/    the profile service (cache + live-update events)
  upload/     file uploads to S3-compatible object storage (minio-go)
  queue/      background jobs (River)
  graph/      GraphQL handler, resolvers, error formatting, logging
  i18n/       translations (en/ru)
  health/     the /livez (alive) and /readyz (ready for traffic) probes
  devtools/   the /dev page, the API reference, OpenAPI spec
db/
  migrations/ database migrations (goose)
  queries/    SQL the code generator turns into Go (sqlc)
Caddyfile     password proxy for the dashboards
docker-compose.yml
```

Good rule of thumb: start at `internal/app/app.go` (it wires everything) and
follow the call into the package you care about.

### Debugging & reading logs

Logs are structured JSON; every request-scoped line carries a `request_id` (and
`user_id` once authenticated) so you can reconstruct a request end to end. For
how to read them and a symptom → cause → fix table, see
[docs/DEBUGGING.md](docs/DEBUGGING.md).

## Adding your own code

A quick reference (the [walkthrough](#your-first-change-a-walkthrough) shows the
full loop):

- **A GraphQL field:** edit `internal/graph/schema.graphqls` (with a description),
  run `task gen`, then write the new resolver in `internal/graph/resolver/`.
- **A database query:** add it to `db/queries/*.sql`, run `task gen`, then call
  `database.Queries.<Name>`.
- **A migration:** `task migration:create name=add_something`, edit the new file
  in `db/migrations/`. Add first, drop only in the next release: the version before
  must still work on the new schema.

There's a deeper guide for contributors and AI agents in
[AGENTS.md](AGENTS.md) — read it before bigger changes.

## Testing

```bash
task test               # fast unit tests (fakes, no Docker)
task test:integration   # full tests against real Postgres + Redis (Docker)
```

Unit tests use in-memory fakes, so they're fast and need no Docker — write these
for your business logic. Integration tests cover the GraphQL contract (queries,
mutations, the `profileUpdated` subscription), uploads, jobs, translations, and
health against real Postgres + Redis.

## Deploying

The production image is a tiny [distroless](https://github.com/GoogleContainerTools/distroless)
build — no shell, runs as a non-root user. All configuration comes from the
container's environment, so the same image runs in every environment.

Migrations run automatically on startup (with retries), under a Postgres advisory
lock — several copies booting at once against an empty database queue up behind one
another instead of racing. The container reports health via `server -healthcheck`,
which probes `/livez`; point your reverse proxy at `/readyz` instead, so a copy with
a sick dependency is skipped rather than restarted.

`docker-compose.prod.yml` runs the app alone — Postgres, Redis and the object
storage are external services you point `DATABASE_*`, `REDIS_*` and `S3_*` at. It
publishes no host port; it joins the reverse proxy's existing network
(`PROXY_NETWORK`, default `dokploy-network`), which is what lets you run
`docker compose -f docker-compose.prod.yml up -d --scale app=3`.

Full guide, including what to check before raising that number: the meta-repo's
`docs/DEPLOY.md`.

## License

MIT — see [LICENSE](LICENSE).
