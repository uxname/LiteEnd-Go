# AGENTS.md — liteend-go (backend)

The Go port of the LiteEnd backend; it also runs standalone. Inside the LiteStack
meta-repo, the root `AGENTS.md` adds what spans both sides.

Commands are `task <name>` (`go-task <name>` on Arch Linux). Dev tools run as
`go tool <path>` from the `tool` block of `go.mod` — nothing to install.

## Every task

1. **Route.** Read the guide the table below names for your task before writing code.
2. **Read the ADRs** in [docs/adr/](./docs/adr/) that cover the area you change. A
   structural decision gets a new ADR in the same change — when and how:
   [docs/adr/README.md](./docs/adr/README.md).
3. **Write to the standard.** Code, tests, log lines and commit messages follow
   [.agents/CODING_STANDARDS.md](./.agents/CODING_STANDARDS.md). Everything committed is
   English, whatever language the chat is in.
4. **While you work, run only what you changed**: one package or one test, seconds
   instead of a minute ([TESTING.md → While you work](./.agents/TESTING.md#while-you-work)).
5. **Done means green by exit status**, never by the tail of a pipeline: `task check`
   and `task test:cov` both exit 0, run once, at the end. Committing and pushing right
   away? The hooks are that run. Without Docker, run `task test` and say that
   integration and coverage were skipped. A skipped step or a red test is reported with
   its output.

## Where to look

| Your task | Read |
|---|---|
| **Add or change** a resolver, query, permission, list field (copy `profiles`), migration, background or scheduled job, REST route, external call, translation, env variable; auth, errors, logging, subscriptions; **place** a new package in the layers | [.agents/ARCHITECTURE.md](./.agents/ARCHITECTURE.md) |
| **Tests**: unit vs integration, what new code must cover, a coverage floor blocks you | [.agents/TESTING.md](./.agents/TESTING.md) |
| A **gate** is failing | [.agents/QUALITY-GATES.md](./.agents/QUALITY-GATES.md) |
| **Env** vars, admin **dashboards**, volumes, **deploy**; rate limits, health probes, roles, personal data | [.agents/OPERATIONS.md](./.agents/OPERATIONS.md) |
| The **reverse proxy** in front of the app: `X-Forwarded-For`, nginx / Caddy settings, checking a live deployment | [.agents/PROXY.md](./.agents/PROXY.md) |
| **Update dependencies** | inside LiteStack: the meta-repo's ADR-0012, before `task update` |
| **Triage** a failure from the logs | [docs/DEBUGGING.md](./docs/DEBUGGING.md) |
| A **seam** with the frontend (schema codegen, auth audience, CORS + WebSockets, `requestId`) | inside LiteStack: the meta-repo's `.agents/CROSS-PROJECT.md` |
| A change to boundaries, protocols or components | the **architecture model** lives in the LiteStack meta-repo (`docs/architecture/likec4/`) — it moves there, in the same change |

## Guardrails

- **The GraphQL contract holds.** `internal/graph/schema.graphqls` is the source of
  truth and must stay compatible with existing frontends: add fields and types; keep
  operation names, types and the `graphql-transport-ws` subscription protocol as they are.
- **Edit the source, run `task gen`, `git add` its output, then `task check`** —
  `gen:check` compares with the git index, so unstaged output reads as stale. SQL lives in
  `db/queries/*.sql`, the API in `schema.graphqls`; `internal/db/sqlc/**`,
  `internal/graph/generated/**` and `internal/graph/model/models_gen.go` are output.
  Resolver bodies in `internal/graph/resolver/*.resolvers.go` are hand-written and
  survive regeneration.
- **Move the code, never the gate.** A red gate is fixed with a test, a split function
  or a moved package. Coverage floors, `funlen`/`gocognit` thresholds and a layer's
  `mayDependOn` in `.go-arch-lint.yml` stay where they are; a new `internal/*` package
  gets its place in that file.
- **Admin surfaces sit behind auth.** A new dashboard goes behind the Basic-Auth proxy,
  like the existing ones ([.agents/OPERATIONS.md](./.agents/OPERATIONS.md)).
- **Object keys are built by the server** (`objectKey` in `internal/upload/service.go`);
  nothing the client sends becomes part of a storage path.
- **The hooks are the whole guarantee.** There is no CI, so every commit and push runs
  them; `--no-verify` skips all of it.
