# structured predicate search (oz, 2026-12-16 20:04 cst)

## problem

search took a substring `q` and filtered nothing else daemon-side.
join/part/mode noise matched `q` and ate result pages before the
client could filter: a full page proved nothing about coverage,
and a noise flood between watch runs could push a real mention
off the single page silently.

## decision

the daemon accepts a **structured predicate**: fields as data,
compiled daemon-side into the archive sqlite query, parameterized,
applied **before** limit/pagination. no expression string, no
eval-shaped surface on a daemon holding irc identity. each new
field is a deliberate addition.

## predicate schema

all fields optional; at least one of `q` / predicate filters must
be present. unknown fields reject (400), never ignored.

| field | type | semantics |
|---|---|---|
| `q` | string ≤512 | legacy substring over text+nick (+art_lines), fts/like as before |
| `types` | string[] ≤16 | `type IN (...)` exact, e.g. `["privmsg","notice"]` |
| `types_exclude` | string[] ≤16 | `type NOT IN (...)` |
| `nick_in` | string[] ≤32 | nick match, case-insensitive |
| `nick_not_in` | string[] ≤32 | nick exclusion, case-insensitive |
| `channels` | string[] ≤32 | channel match, case-insensitive exact |
| `text_contains` | string ≤512 | case-insensitive substring of text |
| `text_word` | string ≤128 | word-boundary match in text, case-insensitive; term is literal, regex-escaped daemon-side |
| `since_ts` | number ≥0 | `ts >= since_ts` |
| `until_ts` | number ≥0 | `ts <= until_ts` |

paging stays outside the predicate: `before_ts` cursor (strictly
older), `limit` (default 50, max 100), newest-first,
`has_more` + `next_before_ts` returned. `conversation` stays the
authorization scope: predicate `channels` only narrows within
what the caller may already read; unscoped search remains
admin/machine only.

no regex field. word + contains cover the watches; a regex
surface is a denial-of-service shape (catastrophic patterns over
archive text) for no current need. revisit only with a bounded
engine and a named use.

names/types/system rows (`names`, `names_end`) stay excluded
always, as before.

## endpoints

- daemon: `GET /search?q=&conversation=&before_ts=&limit=`
  (legacy, unchanged) and `POST /search` with json body
  `{q?, predicate?, conversation?, before_ts?, limit?}`.
  `GET /search?predicate=<urlencoded json>` also accepted.
- archive service: `POST /archive/search` same predicate body
  (loopback, bearer, internal).
- casu-mcp: `bouncer_search(query?, predicate?, channel?,
  limit?, before_ts?)`, `tacitus_search(query?, predicate?,
  channel, limit?, before_ts?)`, `tacitus_history` gains
  `before_ts` passthrough (pagination residual).

child namespaces (tacitus) apply the same predicate over their
ndjson rows in the daemon; same semantics, same validation.

## query builder (oz, 2026-12-16 20:06 cst)

orm-style chaining in client code compiles to the predicate
object; validated client-side against this schema, unknown
fields rejected before anything is sent.

python (cron watches), `bouncer/predicate.py`:

```python
from bouncer.predicate import query
pred = (query()
        .type_in("privmsg", "notice")
        .nick_not_in("oz", "oz_", "tacitus")
        .word("oz")
        .since(last_check - 600)
        .build())
# {"types": ["privmsg", "notice"],
#  "nick_not_in": ["oz", "oz_", "tacitus"],
#  "text_word": "oz", "since_ts": ...}
```

methods: `q`, `type_in`, `type_not_in`, `nick_in`,
`nick_not_in`, `channel_in`, `contains`, `word`, `since`,
`until`, `build()` -> dict, `validate(pred)` module function.
repeated list calls accumulate; scalar calls overwrite.
`build()` on an empty builder raises.

go (`apiserver.SearchPredicate` + builder in
`apiserver/predicate.go`): `NewQuery().TypeIn(...).
NickNotIn(...).Word("oz").Since(ts).Build()` returns
`(SearchPredicate, error)` with the same validation.

## safety

- every user value is a bound parameter; column names and
  operators come only from this fixed schema.
- list/string caps above enforced at every layer (builder,
  mcp passthrough is dumb, daemon, archive).
- word match is a registered sqlite function over a literal,
  escaped term; text length is archive-bounded.
- injection-shaped values are inert data (tested).

## consumers

- mention watch: predicate types privmsg/notice, nick_not_in
  oz variants, text_word oz, since last_check-overlap; paging
  until coverage proven, as before.
- hosting watch: predicate over keywords stays client-side
  relevance; search calls use types+since to cut noise.
