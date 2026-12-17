# irc state store — central layout/prefs for la.irc + hardchats

status: daemon step built + deployed dec 16 2026 (dc1e16f,
go/API.md state store section); la.irc + hardchats clients
not built yet. clients: la.irc (casu-deck) and hardchats
web. store owner: bownser daemon.

## purpose

one central store both clients read and write, so arrangement
and preferences agree between la.irc and hardchats instead of
living in per-client storage (ini on the deck, localStorage on
web) and drifting. two layers:

1. **shared state** — named, typed, versioned documents on the
   bownser daemon (this spec). the daemon is authoritative for
   conversations; conversation ids are stable
   (`irc:<user>:<server>:<channel>`, legacy
   `irc:<server>:<channel>` = oz). documents reference ids
   only, never copy conversation data.
2. **shared definitions** — semantics both clients must agree
   on (this model + render algorithm; later slash-command
   registry, notify modes, irc formatting) as schema +
   conformance fixtures both implementations test against.
   ui elements and drag interaction stay native per client;
   no shared widget code across wpf and web.

features in scope: drag to reorder entries and groups, typed
groups, derived rooms/dms buckets, pinned section, per-channel
notify and toggles as later documents. non-goals: nested
groups, multi-user shared groups, merge/crdt machinery,
per-client view state in the store.

## the layout document

one document per user, `layout`, schema v1. the document holds
two parallel trees, `rooms` and `dms`, one per object type.
nothing crosses between them: a group belongs to exactly one
tree and only ever contains entries of that tree's type, the
pinned section is partitioned by type, and the regular list is
two type blocks, never interleaved rows.

```json
{
  "v": 1,
  "type_order": ["rooms", "dms"],
  "rooms": {
    "pinned": [
      {"kind": "entry", "id": "irc:oz:ircd.chat:#tcpdirect"},
      {"kind": "group", "id": "g-01j..."}
    ],
    "order": ["$rooms"],
    "groups": {
      "g-01j...": {
        "name": "projects",
        "color": "mint",
        "entries": ["irc:oz:ircd.chat:#casuconsulto"]
      }
    },
    "bucket": ["irc:oz:ircd.chat:#hardchats-test"]
  },
  "dms": {
    "pinned": [],
    "order": ["$dms"],
    "groups": {},
    "bucket": ["irc:oz:ircd.chat:sniff"]
  }
}
```

model rules:

- **two object types.** every entry is a room or a dm, decided
  by the daemon's `dm` flag when the entry is known, and for
  unknown ids (parted room, closed dm) by the target segment
  of the id: `#`/`&`-prefixed = room, otherwise dm. type is
  immutable — an entry never changes tree.
- **derived buckets, special ones.** `$rooms` and `$dms` are
  the special bucket of each tree: every entry of that type
  not in a user group and not pinned is in its bucket, by
  derivation, always — there is no unbucketed state and no
  cross-type bucket. the bucket appears in its tree's `order`
  like a group, so groups can sit above or below it within
  their type block. buckets cannot be renamed, deleted, or
  pinned (v1), and nothing of the wrong type can be dropped
  into one — invalid drop, snaps back. dropping a grouped
  entry onto its own bucket is how it leaves the group.
- **bucket internal order** is the tree's `bucket` list
  (ordered ids). entries not listed there (brand new dm, fresh
  join) append after listed ones in daemon order. dragging
  within a bucket rewrites that list.
- **groups are typed by their tree.** flat, named, optionally
  colored (`color` is a free token; each client maps tokens to
  its palette, unknown token = default). a rooms group only
  accepts rooms, a dms group only dms; creating a group from
  an entry creates it in that entry's tree. group ids are
  client-minted opaque strings (`g-` + ulid/uuid), never
  reused, unique across both trees. empty groups persist until
  deleted; deleting a group returns its members to their
  bucket (appended, in group order). renaming/recoloring is a
  doc write like any other.
- **one home per entry.** an id appears in exactly one place
  in its tree: pinned list, one group's list, or the bucket
  list. assigning it somewhere new removes it from the old
  place. server rejects a doc that violates this, or that
  places an id in the wrong type's tree (422), so client bugs
  surface instead of silently normalizing.
- **pinned section.** floats above everything, separated from
  the regular list by a divider. inside it, entries are
  partitioned by type in `type_order` — pinned rooms block,
  then pinned dms block, never interleaved. within a type
  block, pinned entries and pinned groups interleave in that
  tree's `pinned` order. a pinned group is removed from its
  tree's `order` while pinned; unpinning returns it to `order`
  at the drop position, or the top of its type block if
  unpinned via menu. pinning an entry pulls it out of its
  group/bucket; unpinning returns it to its bucket at the end
  (v1 does not remember the former group; `return_to` is
  the possible upgrade).
- **type blocks.** the regular list renders the two trees as
  blocks in `type_order` (default rooms, then dms). dragging
  the `$dms` bucket header above the rooms block swaps
  `type_order` as a whole; individual rows never cross.
- **pin by drag.** dragging an entry or group header into the
  pinned section pins it at the drop position within its type
  block; dragging a pinned entry below the divider unpins it
  at the drop position. when nothing is pinned, a slim "drop
  to pin" zone appears at the top during a drag and disappears
  after; the divider renders only when the pinned section is
  non-empty (or during a drag). context menu pin/unpin exists
  too — drag is never the only way to do anything (phone,
  accessibility).
- **unknown ids are kept.** a parted room or closed dm keeps
  its slot in the doc; rendering skips ids the daemon doesn't
  currently report, and rejoining/reopening restores its old
  position. this is a feature, not garbage. caps keep it
  bounded: doc ≤ 64 KiB, ≤ 100 groups, ≤ 1000 entry ids total,
  group name ≤ 64 chars.
- **legacy ids** (`irc:<server>:<channel>`) are normalized to
  the full `irc:oz:...` form by the server on write.
- **collapsed is view state, not layout.** whether a group is
  collapsed, what's selected, and scroll position stay
  per-client local (ini / localStorage). group and
  bucket headers roll up unread + mention badges in both
  clients, so a collapsed group with a mention still shouts.

## render algorithm (both clients, fixture-tested)

given the layout doc + the daemon's conversation list:

1. pinned section: for each type in `type_order`, that tree's
   `pinned` entries in order; entry rows render if known,
   group entries render their known members in group order.
2. divider (if pinned section non-empty).
3. regular list: for each type in `type_order`, that tree's
   `order` entries in sequence — groups render known members
   in group order; the bucket (`$rooms`/`$dms`) renders derived
   members: listed ids first (bucket-list order, known ones
   only), then unlisted derived members in daemon order.
4. any group missing from both its tree's `pinned` and `order`
   (corrupt/hand-edited doc) renders at the end of its type
   block rather than vanishing. any entry accounted for
   nowhere lands in its type's bucket by rule 3. nothing the
   daemon reports is ever unrenderable, and no render path
   ever interleaves the types.
5. no layout doc at all (never written): default render is
   rooms block (`$rooms`) then dms block (`$dms`), daemon
   order within each. first write creates the doc.

flattened nav order = visible rows in render order (collapsed
groups contribute their header, not their members).
alt+down / alt+up move to next / previous conversation in
flattened order, wrapping at the ends; alt+1..9 jump by
flattened index; next-unread scans the full render order
including collapsed members (a mention inside a collapsed
group is still reachable). binds are panel-local (window
focused), work while the composer has focus, and must not
steal keys from text editing beyond alt+up/down themselves
(no default textarea behavior binds those). la.irc's existing
`IrcNav` is already index math over a flattened id list — feed
it this order. web implements the same binds; alt+left/right
stay browser history, untouched.

## api

base and auth are the existing casu-deck contract
(`api.casuconsulto.click/bownser`, see API.md): every endpoint
authed, unauthed = 401 before 404, writes own-user only.

- `GET /state/layout` → `{ok, rev, doc}`; `doc: null, rev: 0`
  when never written.
- `PUT /state/layout` `{base_rev, doc, client}` →
  `{ok, rev}` on success; `409 {ok:false, rev, doc}` when
  `base_rev` is stale (server doc included so the client can
  re-render immediately); `422` on schema/model violation
  (duplicate home, caps, bad shapes) with a reason string.
- `client` is a short self-label (`la.irc`, `hardchats-web`)
  recorded with the write and echoed in the ws fan-out so the
  originating client can recognize its own echo. it is a label,
  not an identity — auth decides who you are.
- read-only view (`?user=` / f31 mirror) never writes, and
  renders with the *viewing* user's layout; foreign ids simply
  don't match and everything falls into buckets by the render
  rules. no special case needed.
- machine/mcp tokens: read allowed, write refused (operator
  tooling is not a ui). deck gets its own scoped token acting
  as oz, per the existing contract note — it does not share
  the mcp token.
- rate limit: writes get their own bucket, 60/min/user.
  clients write on drop / on menu action, never during a drag,
  and debounce bursts (rename typing, rapid reorders) into one
  PUT. a drag that ends where it started writes nothing.

ws: on every accepted write, fan out to that user's sockets
`{type:"state", name:"layout", rev, doc, client}` with the
usual monotonic seq. `hello` gains `state: {layout: {rev,
doc}}` so a reconnecting client catches up without a separate
fetch; a resume gap → resync includes it too. a client that
receives its own write back (same rev it just got from PUT)
ignores it.

## client behavior (both)

- optimistic local apply on drop/action, then PUT. on 409:
  server wins, re-render from the returned doc, surface a quiet
  status note ("layout changed elsewhere") — no merge, no
  retry loop. on 422: bug; log loudly, re-fetch, re-render.
- offline cache: last known `{rev, doc}` persisted locally
  (la.irc: ini `[bouncer] layout.json`, same pattern as
  `notify.json`; web: localStorage `hardchatsLayout.v1`).
  edits made offline apply locally and queue as one pending
  doc with its base_rev; on reconnect, PUT it; 409 = server
  wins, same as above. layout never blocks reading or sending.
- drag is native per client (wpf drag/drop; web pointer
  events, touch included — html5 drag alone doesn't cut it on
  the phone). drop indicators show insertion point; dragging a
  group header reorders groups (and into/out of pinned);
  dragging an entry moves it between groups, its bucket,
  and the pinned section. every drag outcome has a context
  menu equivalent: move to group ▸, pin/unpin, rename, recolor,
  delete group, new group.
- unknown doc version (`v` newer than the client knows):
  render buckets-only default, do not write (protect the newer
  client's data), note it in status. unknown *fields* within a
  known version are ignored and preserved on write-back where
  practical (forward compat).

## storage (daemon)

typed documents, not a kv blob endpoint: endpoints are per
named document with server-side schema validation, even though
the storage mechanism underneath is shared. v1 storage is one
atomic json file per user per document under the daemon state
dir (`state/<user>/layout.json`, write-temp + rename + fsync,
rev inside the file, mutex in process) — honest at this scale
(two users, tiny docs) and matches the outbox journal's
fsync-before-ack posture. when the per-service sqlite ruling
(dec 16) lands for bownser, this becomes a `state_docs(user,
name, rev, doc, updated_at)` table with the same api; the file
layout is not a contract, the api is. no kv/upstash anywhere
near this.

## beyond layout: the other documents

the store is the mechanism; layout is the first document.
sequenced after layout proves out, same endpoints pattern
(`/state/<name>`), each with its own schema + fixtures:

- `notify` — the la.irc notify settings (modes off/mentions/
  all/patterns, defaults per channel/dm, global + per-
  conversation patterns), migrated out of the ini so web gets
  the same rules and deck stops being the only place they
  exist. shape carries over from `IrcNotifySettings` as-is.
- `toggles` — `ansi_inline`, `describe_images`,
  `preserve_filename`, ending the duplicated-storage era.
  clients that can't honor a toggle (web has no ansi inline
  yet, say) ignore it without clearing it.
- shared definitions with no state doc: slash-command registry
  (22 commands, currently ported by hand), irc formatting
  parser cases, notify mode semantics — schema/fixture files in
  this repo, consumed by go tests, c# core tests, and web node
  tests. a definition change that breaks one client breaks its
  fixture run, in the open.

schema + fixtures live in this repo under `go/state/`:
`layout.v1.schema.json` (validation source of truth) and
`fixtures/layout/*.json` — each fixture is `{doc,
conversations, expect: {pinned: [...ids], regular: [...ids],
nav: [...ids]}} — ids in exact render sequence, which also
pins the no-intermingling rule`, the flattened render the algorithm must
produce. contract tests cross the seam: daemon validates what
clients write, clients render what fixtures say.

## sequencing

1. daemon: `/state/layout` GET/PUT + validation + ws fan-out +
   hello state + fixtures + tests. deploy is a daemon deploy
   (box), preview discipline applies to the api surface oz
   eyeballs.
2. la.irc: render from doc, drag + menus, alt+up/down, offline
   cache. edge build, oz eyeballs on the lenovo.
3. hardchats web: same render, pointer drag + menus, binds,
   cache. preview first, prod on oz's say.
4. `notify` + `toggles` documents, ini/localStorage become
   caches, old keys retired after both clients read the store.

each step lands usable on its own: daemon alone changes
nothing visible; la.irc alone already syncs with itself across
restarts; web joins when ready and inherits oz's arrangement.

## open questions

- pinned buckets: out in v1 (above). default stands unless oz
  reaches for it.
- unpin returns an entry to its bucket, not former group.
  `return_to` is the known upgrade.
- group color tokens: free strings, clients map. a shared
  token list can come from the themes work later; not a blocker.
- does the pinned section collapse as a whole? default: no,
  pinned means always visible — that's the point of pinning.
- alt+up/down wrap: default wrap, matching existing `IrcNav`
  step behavior.
