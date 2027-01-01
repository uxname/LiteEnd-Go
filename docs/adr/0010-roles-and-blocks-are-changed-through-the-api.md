# ADR 0010: Roles and blocks are changed through the API

- **Date:** 2027-01-01
- **Status:** accepted

## Context

Roles and blocks were changed by hand in the database, plus a `DEL` in Redis repeated
after a second. [ADR-0005](./0005-a-blocked-user-is-refused-at-authentication.md)
rejected an admin mutation as a privileged API for a rare action; admin screens need it.

## Decision

- `setProfileRoles`, `blockProfile`, `unblockProfile`, all behind `PROFILES_MANAGE`.
- **Somebody can always manage profiles.** Each change runs in one transaction that
  first takes a Postgres advisory lock, then refuses (`LAST_ADMIN`) to demote or block
  the last unblocked holder of `PROFILES_MANAGE`. The lock covers every copy of the app.
- Nobody blocks themselves (`SELF_BLOCK`). Giving up one's own role is allowed while
  another manager exists.
- **A write empties the cache, it does not refill it.** After a role change, a block or
  a profile edit the key holds an empty value for `ProfileCacheHoldTTL`, longer than any
  read in flight can take; reads only add, so none of them can restore the old row.

Refusing at authentication stays as ADR-0005 has it.

## Alternatives

- **Lock only the changed row:** two admins demoting each other lock different rows,
  and both succeed.
- **Serializable transactions:** the same guarantee, plus retry code.
- **Writing the new row into the cache:** two writes can reach Redis in the other order
  than they committed, and a profile edit would then un-block its owner for 5 minutes.

## Consequences

- A change applies from the next request and the next WebSocket operation. A socket
  already open is closed within `WSBlockCheckInterval`; a request already running
  finishes.
- If Redis cannot be written at the moment of a change, the old copy may be served until
  `ProfileCacheTTL`; it is logged at ERROR.
- SQL edits stay possible (the first administrator) and are outside these rules.
