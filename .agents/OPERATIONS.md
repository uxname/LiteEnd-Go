# Operations — admin surfaces, data, environment

## Auth is mandatory on every admin surface

- An external dashboard (pgweb, RedisInsight, River UI) is reachable
  only as a site in the `Caddyfile`, served by the Basic-Auth proxy `admin_proxy`
  (`docker-compose.yml`); the dashboard's own service lists no `ports:`. A new
  dashboard follows the same pattern.
- The app's own dev pages (`/dev`, `/playground`, `/docs`, `/openapi.yaml`) are
  wrapped with `middleware.BasicAuth` using `ADMIN_USER` / `ADMIN_PASSWORD`.
- Garage's admin API is off, and with it the web UI built into Garage (that UI cannot list
  objects anyway). To look inside the dev storage, list the
  buckets with the CLI in its container, then the objects through the S3 API (the CLI cannot list
  objects; export the two key variables with their `.env` values first, and use your bucket and
  port if you changed them):

  ```sh
  docker compose exec garage /garage bucket list
  curl -fsS --aws-sigv4 aws:amz:garage:s3 \
    --user "$S3_ACCESS_KEY_ID:$S3_SECRET_ACCESS_KEY" \
    'http://localhost:3900/uploads?list-type=2'
  ```

The dev pages ship in production, so there `ADMIN_PASSWORD` is mandatory: the app
refuses to boot on the `admin` default. They also have their own budget of
`config.DevPagesRateLimit` requests per minute per client address, charged
before the password is checked.

Credentials: `ADMIN_USER` / `ADMIN_PASSWORD` (Go side) and `ADMIN_PASSWORD_HASH`
(bcrypt, for Caddy — escape `$` as `$$` for docker compose). Keep all three in sync.
Unset, all three fall back to `admin`/`admin`; the hash's dev fallback lives in
`docker-compose.yml`, not the `Caddyfile`, because Caddy's `{$VAR:default}` only fires for
an **unset** variable and compose always sets every key it lists — an empty one made Caddy
refuse to start.

## Persistent state

**The app container holds none.** Every byte it keeps lives in a service beside
it — Postgres, Redis, or the object store — so one copy of the app is
interchangeable with the next, and `docker-compose.prod.yml` declares no volume
at all.

Locally those services are **named Docker volumes** — nothing is bind-mounted to
the repo. `docker-compose.yml` declares all four at the bottom:

| Volume | Holds | Owner uid |
|---|---|---|
| `postgres` | Postgres data (inspect via pgweb, not raw files) | postgres |
| `redis` | Redis data (inspect via RedisInsight) | redis |
| `garage-meta` | Garage cluster metadata and the object index | root (the image sets no user) |
| `garage-data` | the uploaded files themselves | root (the image sets no user) |

Do **not** bind-mount Postgres/Redis data into the repo: root-owned `0700` files
under `./data` break `go test ./...`.

Uploaded files go to S3-compatible object storage (minio-go client), and the link
the API returns points **straight at the storage** — the app never serves file
bytes, and there is no download route to break. What that link IS depends on
`FILE_VISIBILITY`: private (the default) means a **signed** link that expires
after `FILE_LINK_TTL_MINUTES`, against a bucket closed to anonymous readers;
public means the permanent link ADR-0002 used to hand out, against an open
bucket. Dev and the scale stand run a [Garage](https://garagehq.deuxfleurs.fr)
for this, initialized on `up` by a `garage-init` container (layout, access key,
bucket, and opening or closing it to match the mode — no manual step).
That initializer needs **Docker Engine 27.4+**: it mounts the Garage binary out of
the Garage image (`type: image`), the only way to run a CLI from an image built
`FROM scratch`.

## Health probes

Two endpoints, not interchangeable:

- **`/livez`** — "is this process alive?", touches nothing external (both probes skip
  the rate limiter, which needs Redis). The image's
  `HEALTHCHECK` (`server -healthcheck`) probes this, because an orchestrator
  *restarts* whatever fails liveness: if it pinged the database, one database blip
  would restart every copy at once.
- **`/readyz`** — "can this copy serve traffic?": Postgres and Redis, 503 when
  one is unusable. The heap reading rides along in the body as diagnostics and
  never changes the answer — a load spike would otherwise pull every copy out of
  rotation at once, and restarting a leaking copy is liveness' job. This is what the **reverse proxy** should gate traffic on,
  so a copy with a sick dependency is skipped rather than killed.

## Deploy

- `docker-compose.yml` — local dev, all-in-one (app + db + redis + Garage +
  dashboards).
- `docker-compose.prod.yml` — production, **app only**: Postgres, Redis and the
  object storage are external services the production config points
  `DATABASE_*`, `REDIS_*` and `S3_*` at.
- It publishes **no host port**. It joins an existing external network named by
  `PROXY_NETWORK` (default `dokploy-network`) where the reverse proxy already
  runs, and the proxy reaches port 4000 directly. That is what lets several
  copies run side by side: `docker compose -f docker-compose.prod.yml up -d
  --scale app=N`.
- Migrations run on startup under a Postgres advisory lock, so copies starting at
  the same moment against an empty database queue up instead of racing. The port opens
  only after them, so the image's `HEALTHCHECK` allows ten minutes; run a longer
  migration by hand first (`task db:migrate`).
- On `SIGTERM` the app drains requests for up to 15 s, then jobs for up to 8 s (then cancels them); the prod
  compose gives it 30 s before the kill (`stop_grace_period`).
- Before raising N, size two variables: `DB_POOL_MAX` and `TRUSTED_PROXY_HOPS`
  (below).
- Images are named `liteend`, prefixed/tagged via `IMAGE_REGISTRY` / `IMAGE_TAG`;
  build and push with `task docker:build` / `task docker:push`.
- Full guide: the meta repo's `docs/DEPLOY.md`. Why storage and the client
  address are shaped this way:
  [ADR-0002](../docs/adr/0002-object-storage-and-trusted-client-ip.md).

## Background jobs

Jobs live in Postgres (`river_job`). Redis stays for rate limits, the profile cache and
subscriptions.

**Finished jobs are deleted** by River's cleaner, which the leader runs every 30 s:

| Job ended as | Kept |
|---|---|
| completed | 1 minute (also the window in which a duplicate is refused) |
| cancelled | 24 hours |
| failed for good | 90 days, with no cap on the count |

**Load on the database is bounded.** Each copy has a second pool of
`config.QueueDBPoolMax` (5) connections that only River and the job handlers use, and runs
5 jobs at once. Requests keep their own `DB_POOL_MAX`; enqueueing uses that one. The
server-side work is still shared: polling once a second, and inserts, updates and deletes
for every job. An idle copy costs a few transactions a second.

**Connect directly, or through a session-mode pooler.** PgBouncer in transaction mode is
not supported: new jobs arrive by `LISTEN`, the migration lock at start is held by a
session, and the app sets `statement_timeout` when it connects. River has a polling-only
mode (`Config.PollOnly`, [docs](https://riverqueue.com/docs/pgbouncer)) that drops
`LISTEN`; the template does not enable it, and it would not lift the other two limits.

**Upgrading a deployment from asynq.** Jobs still in Redis are not moved, and the new
release never runs them. If none may be lost: stop sending requests to the old copies,
wait until asynqmon shows no pending, active, scheduled or retry task, then replace them.
Tasks it shows as archived have already failed and are left behind too. Afterwards the
`asynq:*` keys in Redis can be deleted; they hold job arguments.

## Environment

`.env.example` is the documented contract — keep it in step with
`internal/config/config.go`, and see the meta-repo's `docs/ENV-CONTRACT.md` for the
pairs that must match the frontend.

Four variables deserve special care:

- **`NODE_ENV`** must be `development`, `test` or `production` — anything else
  (`Production`, `staging`, …) stops the boot. `production` switches on every
  hardening in `config.Load`: a non-empty `CORS_ORIGIN`, a non-default
  `ADMIN_PASSWORD`, no GraphQL introspection or field suggestions, masked internal
  errors, HSTS. `OIDC_MOCK_ENABLED=true` is refused unless `NODE_ENV` is
  `development` or `test`, and a mock-mode boot logs `oidc_mock_enabled`.
  `docker-compose.prod.yml` pins `NODE_ENV: production` and
  `OIDC_MOCK_ENABLED: "false"`, so a `.env` copied from `.env.example` cannot turn
  the production artifact into a mock-auth deployment. Run staging as production.
- **`CORS_ORIGIN`** is a comma-separated allowlist that gates **both** HTTP CORS and
  the **WebSocket handshake** (`internal/graph/handler.go`). A value that is merely
  wrong for CORS also refuses subscriptions from that origin. Entries are
  trimmed. An empty list splits the two consumers: HTTP CORS falls back to allow-any
  (go-chi/cors default), while the WebSocket handshake is **never** allow-all — it
  then admits only same-origin and Origin-less (non-browser) clients, in every
  environment. Production refuses to boot on an empty list; set it explicitly
  everywhere else too, including staging.

  **Never write `CORS_ORIGIN=*`.** The two consumers disagree about it: go-chi/cors
  treats `*` as allow-all, while the WebSocket patterns are matched against
  `scheme://host` with `path.Match`, and `*` does not match the `/` in it. The result
  is every HTTP origin allowed and every browser WebSocket handshake refused with 403.
  List origins explicitly instead. Production refuses to boot when the list holds `*`.

- **`DB_POOL_MAX`** (default 10) is the pool size of **one** copy: replicas x
  (`DB_POOL_MAX` + 5, the job queue's pool) stays below the Postgres `max_connections` limit (default 100), with
  room left for migrations, `psql` sessions and the dashboards. Cross it and Postgres
  refuses new connections — copies start failing `/readyz` in turn while each one
  looks fine on its own.

- **`TRUSTED_PROXY_HOPS`** (default 1) is how many reverse proxies actually sit in
  front of this app. The client address — the rate limiter's key — is taken that
  many entries from the **right** of `X-Forwarded-For`, because a proxy that appends
  to that header leaves only the rightmost entries beyond the caller's reach.
  **That is a requirement on your proxy, not a property of the header**: a proxy
  configured to forward the request untouched appends nothing, and then the
  rightmost entry is the caller's own. Per-proxy settings and a one-request check:
  [PROXY.md](./PROXY.md).
  `0` means no proxy, and then `X-Forwarded-For` and `X-Real-IP` are ignored
  entirely. Two is a perfectly normal value (a CDN or cloud load balancer in front
  of your own proxy). Both mistakes are silent: too **high** and the caller pads the
  header until the count reaches its own entries, picking its rate-limit key and
  getting a fresh bucket per forged value; too **low** and you read an address one
  of your proxies wrote about another, which is identical for everyone, so the whole
  internet shares one bucket and normal traffic starts hitting 429.

Storage (`S3_*`) has one trap worth stating: **`S3_ENDPOINT` and
`S3_PUBLIC_BASE_URL` are two different addresses of the same bucket** — the first
as the app reaches it from inside the network, the second as the browser resolves
it from outside. In `private` mode it ends in the bucket name; in `public` mode it is
whatever address serves the bucket (the dev Garage: path-less). A file's permanent address is the second
value plus `/` plus the object key, and that string is what lands in the database.

Two more (`FILE_*`), and they are a security setting, not a tuning knob:

| Variable | What it does |
|---|---|
| `FILE_VISIBILITY` (default `private`) | `private`: the bucket refuses anonymous readers and every download needs a link the API signed. `public`: the bucket is world-readable and links never expire. The value also decides what `garage-init` does to the bucket, so changing it is a variable **and** an `up -d`. |
| `FILE_LINK_TTL_MINUTES` (default 60) | How long a signed link lives, 1…10080 (the S3 signature limit). A link is a bearer token for one object, so shorter is safer — but it must outlive the page holding it, or the user sees a broken image. An hour covers a cached page, a long lazily-loaded list and an idle tab. |

In private mode `S3_PUBLIC_BASE_URL` must be `<public S3 API address>/<bucket>`,
because a signed link is that prefix plus the key and a SigV4 signature covers
the host and path it was made for. The app refuses to boot otherwise, and any
proxy in front of the bucket must pass `/<bucket>/*` through **unchanged** — a
rewritten path or `Host` turns every link into `SignatureDoesNotMatch`. Why files
are private at all: [ADR-0003](../docs/adr/0003-files-are-private-and-served-through-signed-links.md).

## Limits on untrusted work

The table names each limit by its constant in `internal/config/constants.go`; read
the value there. Every rate budget is a Redis GCRA limiter (`redis.Limiter`) and
fails open if Redis does not answer within `RedisRequestTimeout` — noisily, one
`rate limiter unavailable` Warn per event. Client addresses
are the one `TRUSTED_PROXY_HOPS` resolves; IPv6 ones are bucketed by /64.

| What | Budget | Where |
|---|---|---|
| HTTP requests except the two probes, and every GraphQL operation sent over a WebSocket | `RateLimitMax` per `RateLimitWindow` per address (`rl:auth:<ip>` for /graphql and /upload) | `middleware.RateLimit`, `graph` `wsOperationCharge` |
| GraphQL query | `GraphQLMaxQueryBytes`, `GraphQLMaxFields` (a fragment counts at every spread), `GraphQLParserTokenLimit`, `GraphQLComplexityLimit` — all but the last refused before validation or cache | `graph.NewHandler` |
| WebSocket | authenticated `connection_init` within `WSInitTimeout`; ping every `WSPingPongInterval`; frames up to `WSPayloadReadLimit`; `WSMaxSubscriptionsPerConn` live subscriptions; `WSMaxConnsPerUser` open sockets per user per replica (the next is closed with 1013); closes when its bearer token expires | `graph.NewHandler` |
| `addTestJob` | `TestJobMessageMaxLen` characters; `TestJobsPerMinute` per user | resolver |
| Uploads | `UploadFilesPerHour` per user; `UploadMaxConcurrent` at once per copy (503 beyond) and `UploadMaxConcurrentPerUser` of them per user (429), because a file is held in memory until it is stored | `upload.Handler` |
| Dev pages | `DevPagesRateLimit` per minute per address | `app.devGate` |

A request's query gives up after `config.DBQueryTimeout`, so a frozen Postgres
answers `SERVICE_UNAVAILABLE` or an error instead of hanging; migrations are not
bounded by it.

Profile events use **one** Redis subscription per process (`PSUBSCRIBE
profile:updated:*`), fanned out in-process — a client cannot open Redis
connections by subscribing. An event a slow subscriber has not read yet is replaced by
the newer one, so it always ends on the latest state. The decision record is [ADR-0004](../docs/adr/0004-websocket-is-budgeted-like-http.md).

## Changing a role

An administrator does it through the API: `setProfileRoles(id, roles)`
([ADR-0010](../docs/adr/0010-roles-and-blocks-are-changed-through-the-api.md)). Find the
`id` with `profiles` or `profilePage`. The last unblocked administrator cannot be demoted.

**The first administrator** is made in the database, as is anything when no
administrator can sign in:

```bash
# With the backend's DATABASE_* and REDIS_* exported. REDISCLI_AUTH, not -a: an
# argument shows the password in the process list.
PGPASSWORD="$DATABASE_PASSWORD" psql -h "$DATABASE_HOST" -p "$DATABASE_PORT" \
  -U "$DATABASE_USER" -d "$DATABASE_NAME" \
  -c "UPDATE profiles SET roles = '{USER,ADMIN}' WHERE oidc_sub = '<sub>';"
REDISCLI_AUTH="$REDIS_PASSWORD" redis-cli -h "$REDIS_HOST" -p "$REDIS_PORT" DEL 'profile:sub:<sub>'
```

The auth path reads a profile from its Redis copy (`profile:sub:<oidc_sub>`, kept for
`config.ProfileCacheTTL`), hence the `DEL`: without it a SQL change waits for the copy
to expire. Repeat the `DEL` after a second: a request that read the old row just before
the `UPDATE` may have cached it again.

Without `psql` or `redis-cli` on the machine, run them inside the compose
containers: `docker compose exec db psql -U <user> -d <database> -c "..."` and
`docker compose exec redis redis-cli -a <redis-password> DEL 'profile:sub:<sub>'`.

## Blocking a user

A blocked person is refused with `ACCOUNT_BLOCKED` (403) in GraphQL, 403 on
`/upload`, and close `4403 ACCOUNT_BLOCKED` on a WebSocket, open or new. An administrator blocks
with `blockProfile(id)` and lifts it with `unblockProfile(id)`; it applies from the next
request. Nobody blocks themselves or the last administrator. In SQL (same `DEL` as
above): `UPDATE profiles SET blocked_at = now() WHERE oidc_sub = '<sub>';`, and
`NULL` to unblock. To find `<sub>` from a `user_id` in the logs:
`SELECT oidc_sub FROM profiles WHERE id = <id>;`

What the block does not reach:

- An open WebSocket is closed within `config.WSBlockCheckInterval`, not at once.
- A file link signed earlier works until it expires (`FILE_LINK_TTL_MINUTES`); in
  `public` mode links never expire, so delete the files.
- Jobs already queued still run.
- The person can still sign in at the identity server and can create a new account
  there. Suspend it there as well.

## Personal data, and deleting a person

| Where | What | Kept |
|---|---|---|
| Postgres `profiles` | `oidc_sub`, display name, bio, avatar link | until deleted |
| Postgres `uploads` | original filename, uploader's IP, owner | until deleted |
| Postgres `river_job` | job arguments (the test job: user id and message) | about a minute once done; 90 days if it failed for good |
| Object storage | the files | until deleted; a replaced or removed avatar is deleted at once ([ADR-0006](../docs/adr/0006-a-replaced-avatar-file-is-deleted.md)) |
| Redis `profile:sub:<sub>` | a copy of the profile | 5 minutes |
| Logs | IP addresses, `user_id` | as long as your log storage keeps them |
| Identity server | email, name, credentials | see its own documentation |
| Backups | all of the above | until they rotate out |

There is no delete operation, and **the order matters**: `uploads.uploader_profile_id`
becomes `NULL` when the profile goes, and with it the only link from the person to
their files.

1. Suspend the account at the identity server and wait until its tokens have expired;
   otherwise the next request creates the profile again. Blocking is not enough:
   the block is deleted with the profile.
2. List the files and delete them from the bucket with your storage's own tool:
   `SELECT filepath FROM uploads WHERE uploader_profile_id = <id>;`
3. `DELETE FROM uploads WHERE uploader_profile_id = <id>;`
4. `DELETE FROM profiles WHERE id = <id>;`
5. `DEL 'profile:sub:<sub>'` in Redis.
6. Delete the account at the identity server.

A copy survives in logs and backups until they rotate out: say so in the answer to the
person, and repeat steps 2-5 if you ever restore an older backup.

## A stored avatar is checked again on every read

`avatarLink` signs a stored avatar only if `uploads` names this profile as its owner, so
an avatar uploaded before migration `00002` (which added the owner) shows as empty until
it is uploaded again. ADR-0003 says a read does not re-check; the code is the
stricter of the two, on purpose.
