# ADR 0009: A list is read by cursor, by numbered page, or both

- **Date:** 2027-01-01
- **Status:** accepted

## Context

The guide allowed cursor pagination only, and there was no list to copy. Products built
on the template also need admin tables with a total and page numbers, and wrote their
own offset paging against the rule.

## Decision

Both are supported, as separate fields over the same query, filter and order: a Relay
connection (`profiles`) and a numbered page with a total (`profilePage`). The order is
always (sort key, id), sort fields are a GraphQL enum, a page holds at most 100 entries.
The shared code is `internal/graph/resolver/paging.go`; there is no generic list or
query builder. When to use which: [.agents/ARCHITECTURE.md](../../.agents/ARCHITECTURE.md),
"A list field".

## Alternatives

- **Cursor only:** stable and cheap, but no "jump to page" and no total.
- **Numbered pages only:** rows shift under inserts, and deep pages get slower.
- **One field taking both `after` and `page`:** half of its arguments and results would
  be meaningless in each use.

## Consequences

- The total costs a `count(*)` per page request.
- A cursor belongs to one sort order and is refused with another. Changing the filter
  while keeping a cursor is not detected: a client starts again from the first page.
- An entry renamed while someone pages by name may be seen twice or not at all.
