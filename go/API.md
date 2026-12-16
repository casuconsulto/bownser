# bownser api (f20) — routing decision + deploy shape

status: DEPLOYED dec 14 2026 ~02:30 cst, oz approved all three
legs. https://api.casuconsulto.click/bownser/* live: unauthed
401, authed status/conversations/health 200, namespaced ids
(irc:ircd.chat:#tcpdirect), other api routes unaffected
(/player/health 200, /budget 401 as before). chain as built:
ec2 caddy handle /bownser* (prefix kept) -> cloudzy caddy
handle_path /bownser* (prefix stripped) -> daemon 127.0.0.1:8015.
box .env carries BOUNCER_UI_PASSCODE_HASH/BOUNCER_UI_SECRET
(copied blind from hardchats vercel env), BOWNSER_API_LISTEN,
BOWNSER_API_TRUST_PROXY. caddy backups on both boxes
(Caddyfile.bak-*-bownser-api).

## decision (tacitus, dec 14 2026)

- public path: `https://api.casuconsulto.click/bownser/*`
  (path on the shared api host, same shape as /player, /budget,
  /agenda — precedent: player api dec 13).
- listener: in the go daemon on the cloudzy box,
  `BOWNSER_API_LISTEN=127.0.0.1:8015` (8014 is archive service;
  8015 next free in the box's 80xx family). loopback only; the
  box's caddy is the only public hop on that side.
- proxy chain: ec2 caddy (api host, tls termination there, as
  today) `handle_path /bownser/*` reverse_proxy to cloudzy caddy
  over https, which reverse_proxies to 127.0.0.1:8015.
  `BOWNSER_API_TRUST_PROXY=true` on the daemon so rate limiting
  keys on the real client ip from x-forwarded-for.
- preview/dev variant: `bownser api` subcommand standalone on
  loopback (static state, connected=false), or daemon with
  listen set on a dev config. no preview host route until f24
  needs one; switch flips are oz's.
- auth: passcode -> hmac session (hardchats wire shape, secret
  family BOUNCER_UI_SECRET/BOUNCER_UI_PASSCODE_HASH — values must
  be added to box .env from wherever hardchats holds them; never
  in git), machine bearer BOWNSER_API_TOKEN optional. every
  endpoint authed incl /health. signed requests rejected for
  browser clients (secret in client code = bearer with steps).

## deploy legs (done dec 14 2026, oz approved)

1. box .env additions (values oz/tacitus from hardchats secret
   store): BOUNCER_UI_PASSCODE_HASH, BOUNCER_UI_SECRET (if set
   there), BOWNSER_API_LISTEN=127.0.0.1:8015,
   BOWNSER_API_TRUST_PROXY=true. then restart bouncer-go
   (brief irc reconnect) with the new binary.
2. cloudzy caddy: site/block proxying a path (or dedicated
   host label) to 127.0.0.1:8015, reload caddy.
3. ec2 caddy (api host): `handle_path /bownser/*` reverse_proxy
   to the cloudzy endpoint, reload caddy. this is the
   prod-affecting one: shared api host config.
4. verify: unauthed curl 401, authed /bownser/status 200,
   rate-limit trip, then f21 pubsub builds on it.

rollback: remove caddy blocks + unset BOWNSER_API_LISTEN +
restart daemon; kv ingest/outbox path untouched throughout
(f24 retires it later, on evidence).

## f21 pubsub (built dec 14 2026, DEPLOYED dec 16 2026 ~02:51 cst
## with f22, oz approved — see f22 section)

websocket at `GET /bownser/ws` (daemon path `/ws`), auth before
upgrade (same session/bearer as f20; browser Origin must be
casuconsulto.click or subdomain). transport decision: minimal
RFC6455 server in stdlib, no vendored dep (rationale in
internal/apiserver/ws.go). caddy reverse_proxy passes upgrade
natively on both hops (cloudzy block verified plain
reverse_proxy; no caddy change needed).

protocol: json envelopes, seq monotonic per daemon run.
server: hello{seq,status,conversations,mark_read}, event,
users (channel-scoped snapshot on change), status, mark_read,
send_state{client_id,state:queued|sent}, resync, subscribed,
ack, error, pong. client: subscribe{conversations},
message{client_id,conversation,text,kind?},
control{client_id,conversation,action:join|part|topic|mode|raw,
text}, mark_read{conversation,event_id}, ping.
resume `?last_seq=N`: replay ring (1000) after hello, gap ->
resync. slow consumers dropped close 1013, publish never
blocks irc. per-connection publish limit 120/min.
client messages route through submitOutbound (same slash-
command/pacing/sanitization/echo semantics as kv outbox);
ws ids ack as send_state, the shape f22's queue publishes.
mark_read in-memory only until f22.

## f22 persistent outbox (built dec 14 2026, DEPLOYED dec 16 2026
## ~02:51 cst together with f21, oz approved)

storage decision (labeled in internal/outboxstore): stdlib
append-only journal + snapshot compaction, not sqlite
(modernc = huge dep tree, mattn = cgo; both break the zero-dep
static binary for a queue with no queries) and not kv (network
dep for a local queue). one json record per line, crc32 per
record, fsync on enqueue/ack/mark_read. open truncates at the
first torn/corrupt record. compaction = snapshot temp file +
fsync + rename + dir fsync when >256KiB and mostly dead.

semantics: ws publishes and kv outbox items journal before
dispatch (ws ack envelope now means persisted); journal ack
fsyncs before send_state sent / kv ack; at-least-once (crash
between wire send and journal ack = one duplicate on replay).
pending replays in journal order on boot; wire failures stay
pending and redispatch on a 1s retry tick once irc is up.
dedupe by id (ws:<client_id> / kv id): pending dup = one send,
acked dup within the 1000-id tombstone ring = send_state sent
republished / kv acked without resending. cap 5000 pending
(BOWNSER_OUTBOX_MAX), overflow refuses (ws error envelope, kv
item left for next poll), never drop-oldest. mark_read
journaled before broadcast; hello markers survive restart.
derived messages (np line, ai result, id "") not journaled;
their command item is, until its ack.

config: BOWNSER_OUTBOX_PATH default <LOG_DIR>/outbox-journal.ndjson
(box: logs/ beside the ndjson archive, file 0600), "off"
disables to f21 in-memory behavior. journal open failure logs
loudly and continues unpersisted — irc is the job. backup =
copy the file; rollback = delete it (kv items redeliver, ws
items resend by client_id) or BOWNSER_OUTBOX_PATH=off + restart.
kv polling/cadence unchanged until f24 web migration.

deployed dec 16 2026 ~02:51 cst (oz "do the things" 02:36):
binary built from main d1532cd (includes ansi rule 8; static,
-ldflags version stamp, all go packages pass), swapped in with
rollback backup bownser.bak-81d5101-rule8-pre-f21f22 (the
running 81d5101+rule8 binary; older
bownser.bak-81d5101-pre-rule8 retained), box source
fast-forwarded 81d5101 -> d1532cd, bouncer-go restarted, no
env change. verified live: active NRestarts=0, rejoined
#tcpdirect, sasl + nickserv identified, wss through both
caddy hops unauthed 401 / authed hello, ws publish (dm to
self) send_state queued->sent + live echo event, journal
logs/outbox-journal.ndjson 0600 with enqueue+ack+mark_read
records, second restart: mark_read marker survived in hello,
no duplicate resend, zero error/warn/failure log lines since
deploy, hardchats kv api alive (401 unauth), rss ~13.4mb.
note: /bownser/status version field reports "" (ldflags stamp
not wired into apistate) — cosmetic, unfixed. rollback =
previous binary + restart; journal file can stay (old binary
ignores it).

## f23 granular read endpoints (built + DEPLOYED dec 16 2026
## ~03:03 cst, oz "do the things")

all GET, auth-first (401 unauthed, archive/state never touched),
f20 general rate limit unchanged. conversation ids are opaque
query params, never path segments — f27's final shape
`irc:<user>:<server>:<channel>` is additive (same paths/params).

- `GET /bownser/conversations` (f20, now carries `topic`)
- `GET /bownser/channels` -> {ok, channels:[conversation...]}
  non-dm only, same shape, sorted
- `GET /bownser/users?conversation=<id>` ->
  {ok, conversation, users:[{nick,modes,prefix}], count}
  snapshot-on-request, ops-first; dm = single peer row;
  unknown conversation 404, missing param 400
- `GET /bownser/history?conversation=<id>&before_ts=&limit=`
  -> {ok, conversation, messages:[archive rows raw, ascending],
  has_more, limit, next_before_ts?} limit default 100 max 200
  (clamped), bad limit/before_ts 400
- `GET /bownser/search?q=&conversation=&before_ts=&limit=`
  -> {ok, q, results:[newest first], has_more, limit,
  next_before_ts?} limit default 50 max 100, q required <=512
- `GET /bownser/status` -> f20 shape + version (ldflags stamp
  now wired through daemon options — the "" cosmetic gap is
  fixed), uptime_sec, archive_configured
- `GET /bownser/health` -> {ok, connected, version,
  archive:{configured, ok, count, oldest_ts, newest_ts, fts5}}
  daemon health stays 200 when archive is down; archive state
  reported, not conflated

history/search decision: proxy the python archive service
(127.0.0.1:8014, sqlite/fts5) instead of reading sqlite from
go — a sqlite driver breaks the zero-dep static binary, and
fts + ndjson tail-import freshness are already its job. config:
BOWNSER_ARCHIVE_BASE (default http://127.0.0.1:8014) +
ARCHIVE_TOKEN (same name as the archive service; box .env got
it blind-copied from archive.env dec 16 — rotate both places).
unconfigured/down archive = flat 503 {error:"archive
unavailable"}, no upstream detail/token leaked. message rows
pass through raw (art_lines preserved).

snapshots-on-request do NOT yet replace users-dirty ingest
shipping: kv ingest/outbox contract untouched until f24 web
migration retires it with parity check (hardchats ui still
lives on kv).

deployed dec 16 2026 ~03:03 cst: binary from main d818924
(static, stamp d818924, 214 go tests / 13 packages green),
rollback bownser.bak-d1532cd-pre-f23, box source ff
d1532cd -> d818924 via bundle, bouncer-go restarted,
rejoined #tcpdirect, sasl + nickserv accepted, NRestarts=0.
verified through api.casuconsulto.click/bownser/* (session
minted on-box from BOUNCER_UI_SECRET, never printed): every
endpoint unauthed 401 / authed 200, users count 44 with modes,
history+search paged with cursors, unknown conversation 404,
bad limit 400, health archive count 15329 fts5, status version
"bownser d818924", hardchats kv outbox alive (401 unauth),
rss ~13.7mb. rollback = previous binary + restart (ARCHIVE_TOKEN
line in .env can stay; old binary ignores it).

## f24 hardchats web migration + f32 command set (built + DEPLOYED
## dec 16 2026 ~03:20 cst, oz "do the things")

ui transport: ws pubsub + granular reads; kv demoted (decision +
evidence in SPEC f32/f24 note). rollback = ?transport=kv in the
ui (kv polling path kept deployable, daemon ingest/outbox loops
kept), or redeploy previous preview. token handoff:
GET hardchats /api/bouncer/bownser-token (session cookie) ->
{token, apiBase, wsUrl}; token in page memory only, bearer for
reads, ws subprotocol `bownser.bearer, <token>` for the socket
(server selects the name back, never echoes the token; token
never in a url). cors: daemon allowlist casuconsulto.click +
subdomains, preflight unauthed, every actual request authed
incl ws. secret alignment incident: box BOUNCER_UI_SECRET and
vercel's had diverged (dec 14 blind copy did not take) — vercel
value rotated blind to the box value dec 16 (stdin pipe, never
printed); existing ui cookies invalidated once, passcode login
unchanged. handed-off token verified live on daemon /status.

new daemon surface: GET /bownser/recent?conversation=&limit=
(in-memory tail 200/conv, raw event shape — the open-conversation
source kv's window used to be); conversations carry `ui` flag
(ui list persisted logs/ui-conversations.json, seeded from kv
list dec 16 — it was just #tcpdirect); `conversations` push
envelope on list change; hello carries `user`. dm publish fixed
(inbound dm conversation = sender; service notices GLOBAL/
NICKSERV stay dropped, kv parity). control/raw lines no longer
echo as chat rows.

f32 commands (control actions; daemon also intercepts known
slash in message text, unknown slash = chat, // = literal):
op deop voice devoice kick ban unban mode topic invite whois
nick msg notice me away back quote (+ join/part/close/raw).
quote sanitized: single line, 512 cap, QUIT/SQUIT refused.
whois/away numerics (301/305/306/311/312/313/317/318/319/401/
671) surface as system rows in the requesting conversation,
never ingest/archive. execution user-scoped: session = oz,
machine bearer = machine (f27 routing shape).

kv evidence dec 16: intermittent 502 "kv unavailable" under
300ms outbox polling (17/30 polls at cadence, single requests
fine) — rate-shaped. outbox poll now backs off on error
(2.5s doubling to 30s). push still rides ingest fan-out; that
plus auth/upload-token/rollback is why kv is demoted, not
retired. retire ingest/outbox after parity in daily use + push
gets a daemon-side home.

deployed: daemon 486d643 -> f725f8f (service-notice parity) ->
3ddadee (outbox backoff), rollback binaries bownser.bak-*
retained on box, box source ff each time, NRestarts=0, rss
~13.7mib. hardchats prod (api leg, force-target while switch
dev) token hardchats-534zzydjwroabtvqulksskiuh4 verified;
preview (ui leg, canonical-serving under switch dev) token
hardchats-w577f36clddlwnzac4b43xynfq verified; switch untouched
(dev). verified: ws control sequence in #hardchats-test (join/
topic/whois system rows/away/back/quote/quote-QUIT refused/
unknown-slash chat/op/part), cors preflight 204, recent/users/
conversations authed 200 unauthed 401, canonical app.js carries
new transport, jsdom suites all pass (transport 25/25).
oz eyeball owed: logged-in render both transports, phone
long-press/menus, uploads, themes/fonts, push still arriving.
