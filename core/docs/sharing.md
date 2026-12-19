# Libraries and sharing

One model for every product (video, music, audiobooks, podcasts), decided
in MV-74. The contract is `core/api/core.yaml` (tags `libraries` and
`shares`); the evaluator is `core/access`.

## Libraries

- One `libraries` table for all six kinds (`movies`, `shows`, `youtube`,
  `music`, `audiobooks`, `podcasts`). Every library has exactly one owner, a
  user, and everything in it is the owner's. There are no co-owners and no
  per-item owners.
- An admin creates libraries and names their owner; a user an admin flagged
  `may_create_libraries` creates libraries they own. A library may start
  without a folder: folders are attached by the product's admin routes, or
  the library takes uploads.
- `source_mode` is fixed at create: `vault` (the default; imports and
  uploads become encrypted objects) or `native` (the owner's music files,
  read in place from a bound folder, never changed). Native is for `music`
  only, is bound by an admin only, and is refused with `native_disabled`
  while native creation is off.
- A user who owns a library cannot be deleted (`owner_has_libraries`): an
  admin gives the library another owner first.

## Shares

- A share gives a user, or everyone on the server (users created later
  included), a library or one title in it, to `view` or to `download`
  (which includes view), until an optional expiry. A title is the top-level
  thing an app opens: a movie, series, channel, album, book or show. An
  episode or a track is never shared alone, because its parent would stay
  hidden.
- One share per resource and grantee. An expired share gives way to a new
  one; a live one is `share_exists`. Edits carry the share's `revision`
  (`share_conflict` when stale).
- Only the owner shares. Someone who sees a resource through a share cannot
  pass it on (`reshare_not_allowed`).

## Admins

Admins create libraries, manage folders and scans, list every library (its
name, kind, owner and mode, never its contents) and every share, revoke any
share and give a library another owner. They do not see or play a library
they neither own nor were given, and they cannot share another owner's
library (`not_owner`). This is a policy, not cryptography: whoever holds the
root key and the database can read everything, and an admin can make itself
an owner. That is why every share and ownership change is written to the
audit log, with who, what, which library or share, and when; never a title,
a file name or a path. A transfer keeps the library's existing shares (the new
owner can revoke them) and removes the new owner's own shares on it.

## Evaluation

- `core/access` is the only code that reads or writes the shares table (a
  structural test checks it). Products bind a user's `access.Set` (view and
  download scopes over library ids and title ids) into their queries, or
  check one row with `Set.Can`. A library or item the caller cannot see is a
  404, never a 403.
- Every change of who may see what (a share created, changed or revoked, a
  library deleted or given another owner, a user disabled, enabled or
  deleted) moves one global access revision in the same transaction. A set
  is cached by that revision and never served past the earliest expiry of a
  share in it; the token check reads the revision with the session, so a
  request gets its set without another query while nothing has changed.
- After the commit, `OnChange` hooks clean up promptly (play sessions,
  download grants, streams) and tell clients (`access.changed`). The checks
  on every request are the guarantee; the hooks are prompt cleanup.
