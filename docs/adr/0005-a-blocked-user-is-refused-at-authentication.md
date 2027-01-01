# ADR 0005: A blocked user is refused at authentication

- **Date:** 2026-12-26
- **Status:** accepted; "set in the database only" is superseded by ADR-0010

## Context

The backend accepted every valid token until it expired, so an operator had no way to
stop one abusive account. Deleting the profile did not help: the next request created it
again.

## Decision

`profiles.blocked_at` marks a blocked person. The one place credentials become a user
(`auth.Middleware.resolve`) refuses them with `auth.ErrBlocked` (`ACCOUNT_BLOCKED`, 403);
an open WebSocket re-checks on a timer. The operator sets the column in the database, as
with roles.

## Alternatives

- Only suspend at the identity server: a token already issued keeps working.
- An admin mutation: a new privileged API and UI for a rare action; roles have none either.
- Push the block to open sockets over Redis pub/sub: nothing in the app performs the
  block, so there is nothing to publish it.

## Consequences

- A new way to authenticate must go through `resolve`, or blocked users pass it.
- A block takes effect when the cached profile is dropped; open sockets follow within
  `WSBlockCheckInterval`. Each socket costs one profile lookup per interval.
- Signed file links and queued jobs are not revoked.
