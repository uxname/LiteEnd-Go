# ADR 0007: Permissions are a map in code, and GraphQL is closed by default

- **Date:** 2027-01-01
- **Status:** accepted

## Context

Every guarded field checked a role inside its own resolver. A resolver that forgot the
check was open, and nothing noticed. Every check said "ADMIN", so a second role would
have meant finding all of them.

## Decision

1. **Permissions, not roles, in code.** `internal/auth/permissions.go` maps each
   `Permission` to the roles that hold it. It is a constant map: no table, no admin
   screen. A client reads its own as `Profile.permissions`.
2. **Every root field declares its access** in one table,
   `internal/graph/access.go`: public, signed in, or one permission.
3. **One field middleware enforces it** for queries, mutations and subscriptions. A
   field missing from the table is refused with `FORBIDDEN` and logged at ERROR;
   `TestEveryRootFieldDeclaresItsAccess` walks the schema and fails first.
4. Resolvers keep only `auth.Require` (to learn who is calling) and rules about one
   object ("the owner, or a permission").

## Alternatives

- **Refuse anonymous callers only**, with a list of public fields: a signed-in user
  would still reach an admin field nobody guarded.
- **A schema directive** (`@access`): spreads the table over the schema and needs
  generated plumbing; a Go map is checked by the compiler and read in one screen.
- **Permissions in the database:** needed only when an operator must edit them.

## Consequences

- The table covers root fields. A nested field is reachable through every root field
  that returns its type: one that needs more than that root must check itself.
- A subscription is checked when it starts, so the test forbids a permission on one:
  a demoted user would keep the stream. Such a field needs a check per event first.
- A public field would be answered to a blocked person as to any anonymous caller.
  There is none today.
