# bownser status

updated dec 16 2026 ~03:37 cst (phase gate 4: f27 + f33).

- live: go daemon 86ca127 on the box (`bouncer-go`, user oz,
  cap 48/80mb, rss ~14.4mib ps / ~8.7mb cgroup, NRestarts=0),
  oz connected ircd.chat #tcpdirect (sasl + nickserv), hardchats
  ui on ws transport (kv demoted, `?transport=kv` rollback),
  api https://api.casuconsulto.click/bownser/* auth on every
  endpoint incl ws.
- f27 multi-user deployed: ids `irc:<user>:<server>:<channel>`
  (pre-f27 alias resolves to oz), oz = legacy env user one,
  tacitus config prepared disabled-by-config in
  /srv/projects/bownser/users.json (0600, outside git; channels
  #hardchats-test #tcpdirect #casuconsulto). f28 = flip enabled
  + tacitus presence, next gate. do not join channels as
  tacitus before f28.
- f33 sent-ledger deployed: logs/sent-ledger/<user>.ndjson
  hash-chained at the ack seam, GET /sent-ledger query,
  POST /send api path. first live record seq 1 (ws dm-self
  proof).
- hardchats: preview token hardchats-a6lworonly7eiarpsipnihpzqy,
  prod token hardchats-feuqviy2etl53i2v6mwyeg5zfi, switch dev
  (canonical serves preview ui + prod api; flip is oz's).
- rollback: box bownser.bak-3ddadee-pre-f27f33 +
  .env.bak-pre-f27f33 + journal/ui .bak-pre-f27f33. python
  bouncer.service disabled/retained — keep until f28 + a week
  of f27 daily use, then drop (recommendation dec 16).
- oz eyeball owed: hardchats logged-in render on final-shape
  ids, #tcpdirect send/receive, unread badges, kv rollback.
- detail: go/SPEC.md (f27/f33), go/API.md (deploy records),
  go/tests/spec/multi-user.ptest + sent-ledger.ptest.
