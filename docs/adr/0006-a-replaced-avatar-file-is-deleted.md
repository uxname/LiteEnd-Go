# ADR 0006: A replaced or removed avatar file is deleted

- **Date:** 2026-12-26
- **Status:** accepted

## Context

Nothing deleted an uploaded file: every replaced avatar stayed in the bucket with its
`uploads` row. With `removeAvatar`, a person asking for their picture to go would still
have it stored.

## Decision

When `updateProfile` or `removeAvatar` replaces a stored avatar, the backend permanently
deletes the previous file, the object and then the row, **only if it is our object and
this profile uploaded it**. External URLs and other people's files are never touched.

- Deletion runs after the database accepted the new value. The previous value comes from
  that same `UPDATE` (the row is locked), so concurrent updates each see what they replaced.
- A failure is logged (`replaced avatar was not deleted`) and the request still succeeds.
- Object first: if the storage fails, the row still records that the person has the file.

## Alternatives

- **Keep every file.** Personal data piles up that its owner asked to remove.
- **A background job with retries, or a sweeper.** More moving parts than one avatar needs.
- **Row first.** A storage failure would leave a file nothing can trace to its owner.

## Consequences

- There is no undo; a restored database backup may name a file that is gone.
- If the row delete fails after the object is gone, a row points at no object: the one
  exception to the upload-path invariant of ADR-0002.
- No retry: a failed deletion leaves the file until someone deletes it by hand.
- A request of the same user that sets the old file back while it is being deleted ends
  with no avatar. Not guarded.
- A derived product that uses an upload both as an avatar and elsewhere loses it in both.
