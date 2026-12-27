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
  -> {ok, q, predicate, results:[newest first], has_more,
  limit, next_before_ts?} limit default 50 max 100
- `POST /bownser/search {q?, predicate?, conversation?,
  before_ts?, limit?}` structured predicate search (oz dec 16
  2026): fields as data compiled daemon-side before limit —
  types, types_exclude, nick_in, nick_not_in, channels,
  text_contains, text_word, since_ts, until_ts; unknown
  fields 400, no regex. spec + builder api:
  go/PREDICATE-SEARCH.md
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

## f27 multi-user model + f33 sent-ledger (built + DEPLOYED
## dec 16 2026 ~03:37 cst, oz "do the things", ledger tapped 02:49)

conversation ids final shape `irc:<user>:<server>:<channel>`
everywhere published (conversations/events/users/mark_read/
recent). the pre-f27 alias `irc:<server>:<channel>` still
resolves to the primary user (oz) on every endpoint + ws, so
hardchats ui, archive history, journal, and read markers
migrated with no loss (stored markers load under the final id;
ui list + ndjson archive unchanged on disk). hardchats ui now
sends final-shape ids (bwUser from hello/status; legacy alias
still parses client-side).

users: oz = legacy env config (user one, migrated not
duplicated). additional users in BOWNSER_USERS_FILE json on the
box (0600 enforced, refused loudly if looser, outside git):
per-user per-server {host,port,tls,nick,user,realname,
sasl_user,sasl_pass,nickserv_pass,channels}, enabled flag,
per-user api_token. tacitus prepared disabled-by-config (nick
tacitus, channels #hardchats-test #tcpdirect #casuconsulto;
credential installed from ~oz/.tacpass into the 0600 users
file, .tacpass tightened 664 -> 600; contents never printed).
f28 flips enabled. supervisor/send-queue/state/recent/ui-list/
archive namespace (logs/users/<user>/<server>/) are per
(user, server); kv ingest/outbox + heartbeat stay oz-only.
outbox journal items carry user+server; legacy items replay as
oz. read markers per user in the same journal.

auth scoping: session token carries user (pre-f27 tokens with
no user claim still act as oz); per-user static bearer from
the users file; machine bearer unchanged (any conversation).
a user reads/sends/mark-reads only their own conversations
(403 otherwise, incl. ws publish + subscribe fan-out filtered
by owner; hello conversations/markers are the acting user's).
search without a conversation is primary/machine only.
`GET /status` adds `user` + `servers[]` per-(user,server)
{nick,connected,enabled} (oz/machine see all, others own).
`POST /send` {conversation,text,kind?,client_id?} is the api
send path through the same journal/queue seam, source=api.

f33 sent-ledger: append-only per-user hash-chained ndjson at
<LOG_DIR>/sent-ledger/<user>.ndjson (0600, dir 0700, rotation
by size BOWNSER_LEDGER_MAX_BYTES default 8MiB with chain
continuity, no compaction/deletion). written at the ack seam
(wire send succeeded, before transport ack) for every message
send path: ws, kv, api, command-generated (/msg /me /notice,
/np + /ai derived, /quote privmsg/notice). record: seq, ts,
user, server, channel/target, text + sha256 text_hash, source,
outbox_id, prev_hash, hash. control lines never enter it.
`GET /sent-ledger?user=&channel=&text=&since=&until=` ->
{ok, match, chain_ok, record?}; oz queries any user read-only
(f31 shape), other users own only, machine any; broken chain
= 500 chain_ok:false, never an answer from a broken chain.

shadow proof before cutover: new binary against copied
.env/journal/ui-list/ndjson/users state as bownser-shadow in
#hardchats-test only (kv base dead-local so shadow never
polls/acks real outbox): sasl + join, final-shape ids, tacitus
disabled in servers[], isolation 403s, history both id shapes,
api dm-self send + ledger match, rss ~9.7mib.
deployed: daemon 86ca127 (rollback
bownser.bak-3ddadee-pre-f27f33 + .env.bak-pre-f27f33 + journal/
ui .bak-pre-f27f33 retained; users.json + ledger dir are
ignored by the old binary), box source ff 3ddadee -> 86ca127,
NRestarts=0. verified live: oz rejoined #tcpdirect, sasl 903 +
nickserv identify, users count 44, hello mark_read migrated
to irc:oz:ircd.chat:oz, ws dm-self queued->echo->sent, ledger
query match source=ws seq 1 chain_ok, tacitus token sees only
tacitus (oz reads + oz ledger 403), unauthed 401 (loopback +
public api host), rss ~14.4mib ps / ~8.7mb cgroup with two
user configs (tacitus disabled). hardchats preview token
hardchats-a6lworonly7eiarpsipnihpzqy + prod token
hardchats-feuqviy2etl53i2v6mwyeg5zfi driver-verified, switch
untouched (dev). python rollback: bouncer.service still
disabled/retained; recommendation keep until f28 proves
tacitus connection + a week of f27 daily use, then drop (go
binary rollback chain is the real rollback now; python cannot
read the journal/ledger/users state).
oz eyeball owed: hardchats logged-in render on final-shape
ids, send/receive #tcpdirect, unread badges after marker
migration, ?transport=kv still works.

## f28 tacitus identity + f29 drive api/mcp/kill switch (built +
## DEPLOYED dec 16 2026 ~03:47 cst, oz "do the things")

audit first: send/history/search/status already existed
f23/f27-scoped. gaps closed here: join/part were ws-only, child
history/search returned empty pages, no per-user caps, no kill
switch, no mcp surface.

- `POST /bownser/join` + `POST /bownser/part`
  {conversation, reason?}: user-scoped like /send (machine
  excepted), source=api through the same journal/control seam.
  join/part update the session channel set and persist it to
  the users file (child sessions; primary stays env-configured)
  so reconnects + kill-switch re-enables rejoin exactly the
  persisted set.
- child history/search: answered from the child's ndjson
  namespace (logs/users/<user>/<server>/irc-*.ndjson, bounded
  newest-first scan 32MiB, rows raw, history ascending paged
  by before_ts, search substring text+nick newest-first).
  unscoped search stays primary-archive only (apiserver already
  refuses it for child users).
- per-user flood caps across api + ws publishes: send 60/min,
  control 20/min per acting user (machine capped as itself),
  429 {error, retry_after_sec} + Retry-After. send-queue 700ms
  line pacing stays the wire floor.
- kill switch `POST /bownser/user-state` {user, enabled}:
  oz session or machine only (403 otherwise, tacitus cannot
  flip himself), primary refused, unknown user 404, enabled
  must be explicit. persistence first (users.json fresh-read,
  atomic temp+rename, 0600, config retained), then runtime:
  disable cancels the child supervisor + drops the connection
  (send queue stops, journaled items redeliver on re-enable);
  enable starts a fresh supervisor rejoining persisted
  channels. fallback oz holds without the api: flip enabled
  in users.json + restart bouncer-go.
- strict identity (f28): child clients never alt-nick on 433
  and never continue unidentified on sasl failure — disconnect
  with a fatal reason, supervisor stops retrying until
  re-enable. oz primary keeps legacy alt-nick/continue.
- conduct defaults in code/docs: speaks when mentioned/dm not
  unprompted, explicit agent, privacy boundary, no relaying
  oz's private context, flood caps, oz mute/kill. no
  `-- tacitus` tag on his own nick.

mcp surface decided at build: casu-mcp module over standalone
(chassis already owns oauth + per-property endpoints).
`POST mcp.casuconsulto.click/tacitus`, tools tacitus_status/
channels/history/search/send/join/part, upstream this api with
TACITUS_BOWNSER_TOKEN in the ec2 casu-mcp env (0600; twin =
api_token in cloudzy users.json, installed blind box-to-box).
deliberately no enable/disable tool in mcp: oz holds the switch
on the bownser api directly. helper
~/workspace/custom-connectors/custom.casu-mcp/bin/tacitus.py.
casu-mcp 3336678 deployed ec2 dec 16.

deployed: daemon 0305631 (rollback
bownser.bak-86ca127-pre-f28f29 + users.json.bak-pre-f28f29),
box source ff 5d7f913 -> 0305631, one restart (oz rejoined
#tcpdirect, sasl + nickserv +r), NRestarts=0. tacitus channels
staged to #hardchats-test only in users.json before restart,
enabled via kill switch (oz session): sasl 900/903 logged in
as tacitus, MODE +r, joined test only; one explicit agent
self-id line there (ledger seq 1 source=api chain_ok);
part/rejoin clean via /part + /join; then /join #tcpdirect +
#casuconsulto silent, no sends in either (#casuconsulto
tacitus alone at proof time). oz unaffected: #tcpdirect users
44 -> 45. kill switch proven end-to-end: disable -> status
tacitus connected=false enabled=false, oz's #tcpdirect list
45 -> 44; enable -> sasl/+r again, rejoined all three silent,
final state enabled + present in all three. mcp proof:
list-tools 7, tacitus_status connected, tacitus_send to
#hardchats-test only (explicit agent line), ledger seq 2
source=api chain_ok. public api unauthed 401 on
status/join/part/user-state, tacitus token status 200 via
api.casuconsulto.click, hardchats kv api 401 unauth, rss
~14.1mib ps / ~7.2mb cgroup both users connected.
oz eyeball owed: tacitus in #tcpdirect/#casuconsulto user
lists.

## f30 mention monitoring + /ai shim, f31 oz read-only view
## (built + DEPLOYED dec 16 2026 ~04:10 cst, oz "do the things")

watcher placement decided: vm-side, because the bidipoqo spool
+ publisher key live on the vm and f30's point is the
bidipoqo-submit path leaving bownser. `watcher/mention_watcher.py`
(stdlib only) subscribes wss as tacitus (own token file
~/.config/bownser-watcher/tacitus-token 0600, installed blind
from box users.json; https_proxy CONNECT tunnel — direct
sockets time out at tls handshake on vm egress), resume by
persisted last_seq, resync gap refetches /recent. declared
handler `bownser-mention` in wake-trigger hooks/handlers.json:
reconciler re-arms it (pidfile+cmdline, restart budget, off
file ~/hooks/state/bownser-watcher/watcher.off). state
~/hooks/state/bownser-watcher/state.json: seen event ids
(dedupe), pending wakes, per-conversation context buffers,
counters. first boot seeds from /recent without waking;
stale (>1h) mentions counted skipped. before submit, the
bidipoqo payload dir is scanned for the event-id marker so a
crash after spool submit cannot double-wake (spool
authoritative). mentions (leading address only: channel
privmsg/action/notice starting with `tacitus:` after optional
whitespace, case-insensitive — oz dec 19 2026; naming tacitus
mid-sentence, `tacitus,`/`@tacitus` forms, and urls containing
the name incl. tacitus.casuconsulto.click are ordinary) + dms
(non-service) queue a wake;
ordinary traffic buffers + counts, never wakes alone; the
/ai shim notice line is explicitly ignored (one /ai, one
wake). wake = bidipoqo submit origin `bownser-mention`
carrying event/conversation/context/conduct; the worker
composes tacitus's reply and returns an `irc_send` needs
block, the handler agent sends as tacitus via casu-mcp
tacitus_send, verification turn confirms in history. (payloads
instructing the worker to send directly were safety-blocked
twice; one dm payload safety-blocked once, passed on retry.
needs shape is the proven path; block flakiness is a named
risk for live mentions.)

/ai shim (default per spec amendment): oz "/ai <prompt>" in a
channel -> two oz privmsgs in order, "/ai is deprecated —
mentioning tacitus instead" then "tacitus: <prompt>" (bare
/ai -> "tacitus: ping"; in a dm the notice stays in the dm
and the mention privmsgs tacitus directly). both ledgered
source=command, item acks after the mention line. child
session /ai and raw kind stay ordinary chat. aicommand
package, daemon ai handler, and BIDIPOQO_* config deleted —
no bidipoqo code path remains in bownser. rollout staging:
BOWNSER_AI_SHIM_CHANNELS=#hardchats-test during proof, then
cleared + restart: shim is daemon-global now, incl #tcpdirect
(oz-approved behavior change, no announcement post).
rollback = re-enable f8 from git history (aicommand +
BIDIPOQO_* env) or set the staging list to exclude a channel.

f31 read grant: primary user (oz) reads any user's
conversations/channels/status via ?user=<user> (view_user in
response; unknown user 404, non-primary viewing another 403)
and granular users/history/search/recent on tacitus ids.
writes unchanged: oz send/join/part/mark-read as tacitus 403
(api + ws), tacitus reading oz 403 everywhere. pubsub read
mirror: tacitus event/users/conversations/status envelopes
also reach oz connections with envelope user = owner (clients
filter by view); mark_read/send_state never mirror; tacitus
connections never receive oz envelopes. child configured
channels always list ui=true (presence set for the view).
hardchats: header "view: oz" switch, default oz parity;
tacitus view renders his conversations/recent/history/users/
status live, composer + join form hidden, no badges/mark-read
issued, search scoped to viewed conversation; kv rollback
transport hides the switch.

deployed: daemon 46d539e (rollback
bownser.bak-0305631-pre-f30f31 + .env.bak-pre-f30f31), box
source ff via bundle, staged shim restart then global-flip
restart, NRestarts=0, rss ~13.9mib ps / ~10.1mb cgroup both
users connected. hardchats preview token
hardchats-m6tcee27kmej6e2voiukdrlpd4 + prod (force-target,
switch still preview/dev) token
hardchats-g25zs3v57du4bq5yda6tnyd4ei driver-verified,
canonical app.js carries the view switch.
proof in #hardchats-test only (oz joined for the proof,
session-only; dm proof oz<->tacitus): ordinary line buffered
ordinary=1 wakes=0 spool empty; oz mention -> job
bp-20261216-100216-6e359c chain done turn 2, tacitus reply in
channel; dm -> bp-20261216-100513-03a9a2 done, dm reply
(first dm attempt safety-blocked, retry passed); oz /ai ->
notice + mention lines, job bp-20261216-100704-221e29 done,
tacitus hello back (the notice line also woke once before
the ignore fix — duplicate chain bp-20261216-100710-d29d59
left waiting-on-needs, test channel only). watcher re-arm:
kill + reconcile -> new pid twice, counters unchanged, no
duplicate wakes; daemon restart resync deduped, wakes
unchanged. oz unaffected: #tcpdirect 46 users incl tacitus
silent, public unauthed 401, cross-user write/read 403s live.
oz gates: mention tacitus in #tcpdirect to prove live wake
there; eyeball hardchats view switch logged-in (phone too).

## vercel-exit: casu-mcp bouncer + kv switches (dec 16 2026)

oz authorized ~13:35 cst; daemon itself moved cloudzy -> ec2 the
same hour (main chat; loopback 127.0.0.1:8031 behind ec2 caddy
`handle_path /bownser*`, archive service ec2 :8014). public shape
unchanged: `https://api.casuconsulto.click/bownser/*`.

- casu-mcp `bouncer_*` tools (oz's nick) moved off hardchats
  vercel/kv `/api/bouncer/{status,messages,send}` onto this api:
  `/status` + `/conversations` (channels), `/history` (archive),
  `/search`, `POST /send {conversation, text}`. conversation ids
  resolved from `/status` user/server, never hardcoded.
- auth: dedicated `BOWNSER_MCP_TOKEN` in daemon .env (twin of
  casu-mcp's `BOUNCER_MCP_TOKEN`, installed blind on-box) acts as
  primary user oz; revocable without touching passcode session,
  machine token, or per-user tokens. no `-- tacitus` tag anymore
  (oz dec 16: tacitus has his own nick; exact wording, overlong
  rejects). send guardrails unchanged (explicit ask only).
- kv loops: daemon `BOUNCER_API_BASE` now
  `https://api.casuconsulto.click/api/bouncer` -> ec2
  hardchats-relay (:8027, local kv shim, same handlers) — ingest/
  outbox/ack no longer touch vercel, and push fan-out rides relay
  ingest locally. kill switches added anyway:
  `BOWNSER_KV_OUTBOX=off` stops outbox polling,
  `BOWNSER_KV_INGEST=off` stops ingest+heartbeat (push off with
  it); zero value = enabled. rollback = unset + restart. not set
  live: relay made polling local, kv transport rollback intact.
- cloudzy `bouncer-prune.timer` (weekly dry-run vs vercel kv)
  disabled dec 16; unit retained, re-enable is one command.
  prune route exists on the relay if wanted against local kv.
- still on vercel at time of writing: hardchats ui static +
  same-origin `/api/bouncer/*` (auth, push config/subscribe,
  upload-token, archive, bownser-token, kv transport fallback).
  canonical flip is oz's; relay already serves the same surface
  on ec2. vercel kv api/data untouched (retirement is oz's call).

deployed: daemon 3a8e832 on ec2 (rollback
bownser.bak-46d539e-pre-mcptoken + .env.bak-pre-mcptoken),
casu-mcp 06dc636. verified live: unauthed 401; mcp token
/status 200 user=oz connected, oz+tacitus both connected;
conversations/history/search 200 real data; casu-mcp
bouncer_channels/history/search live through new path; go tests
13 packages green, casu-mcp bouncer+contract+tacitus tests green;
tasks/cads/player health unaffected. no proof send (send shape
contract-tested; oz-nick send needs oz's explicit ask).
oz eyeball owed: bouncer_send in anger on his next explicit ask;
hardchats canonical flip decision.

## casu-deck contract (for the deck bouncer module)

base: `https://api.casuconsulto.click/bownser` (stable across
daemon box moves; tls at ec2 caddy). every endpoint authed,
incl /health; unauthed = 401 before 404.

auth shapes (names only, values in box .env/users.json 0600):
- passcode session: `POST /auth {passcode}` -> hmac session
  token (cookie `bouncer_session` or bearer); acts as oz.
  `BOUNCER_UI_PASSCODE_HASH` / `BOUNCER_UI_SECRET` family.
  session ttl 30d sliding: an authed request with under half
  the ttl left returns a fresh full-ttl token as `Set-Cookie`
  plus `X-Session-Token` / `X-Session-Exp` headers — bearer
  clients (la.irc) persist the header token over their stored
  one and never re-ask the passcode in daily use; only 30d
  idle expires. hardchats cookie sessions slide the same way.
- per-user static bearer: `api_token` in bownser users.json;
  acts as that user only (tacitus pattern,
  `TACITUS_BOWNSER_TOKEN` in casu-mcp env is the twin).
- dedicated mcp bearer: `BOWNSER_MCP_TOKEN` acts as oz
  (casu-mcp bouncer module; deck should get its own scoped
  token, not share this one).
- machine bearer: `BOWNSER_API_TOKEN`, any conversation +
  kill switch; operator tooling only, not for ui modules.
- ws browser auth: subprotocol `bownser.bearer, <session
  token>` (token never in url); origin must be
  casuconsulto.click or subdomain. non-browser: bearer header.

rest surface (all json, `ok` field; conversation ids
`irc:<user>:<server>:<channel>`, legacy `irc:<server>:<channel>`
= oz):
- `GET /health` {ok, connected, version, archive{...}}
- `GET /status` {ok, nick, server, connected, version, user,
  view_user, servers[], conversations, uptime_sec}
- `GET /conversations` / `GET /channels` (non-dm) rows
  {id, protocol, user, server, channel, users, dm?, topic?, ui?};
  `?user=<user>` read-only view (oz/machine only)
- `GET /users?conversation=<id>` {users[{nick,modes,prefix}]}
- `GET /recent?conversation=&limit=` live tail (open-conversation
  source), `GET /history?conversation=&before_ts=&limit=`
  archive page ascending + has_more/next_before_ts,
  `GET /search?q=&conversation=&limit=` newest first
- `POST /send {conversation, text, kind?, client_id?}` ->
  {ok, client_id}; journaled, paced, ledgered; per-user caps
  send 60/min control 20/min (429 + retry_after_sec)
- `POST /join|/part {conversation, reason?}` persists channel set
- `POST /user-state {user, enabled}` kill switch, oz/machine only
- `GET /sent-ledger?user=&channel=&text=` hash-chained send proof
- `GET|PUT /state/layout` central layout doc (STATE-STORE.md;
  section below)

ws surface: `GET /ws` (wss via api host), json envelopes, seq
monotonic per daemon run, `?last_seq=N` resume (gap -> resync).
server: hello{seq,status,conversations,mark_read,user,
state:{layout:{rev,doc}}}, state{name,rev,doc,client}, event,
users, status, conversations, mark_read, send_state, resync,
subscribed, ack, error, pong. client: subscribe{conversations},
message{client_id,conversation,text,kind?},
control{client_id,conversation,action,text},
mark_read{conversation,event_id}, ping. fan-out is per-user
(oz also mirrors tacitus read-only, f31); writes are own-user
only (403 cross-user). deck module = one more client of this
contract; no daemon change needed for read/send/ws parity.

## f34 slice 1 typing autocomplete (built + DEPLOYED dec 16 2026, oz go 17:19 cst)

- `POST /complete {conversation, prefix, mode:"inline"}` ->
  `{ok, completion, source: model|retrieval|none, reason?}`;
  `GET|POST /complete/prefs {enabled}` per-user opt-in, default
  off, persisted `<LOG_DIR>/complete-corpus/prefs.json` 0600.
  session-user scoped: corpus is always the acting user's own;
  naming another user/conversation 403, machine 403, reply mode
  400 (slice 2), per-user cap 300/min (429), `/complete` has its
  own per-ip bucket (900/min). kill switch `BOWNSER_COMPLETE=off`.
  requests are not ledgered.
- corpus: own messages only, archive namespaces (privmsg/action
  by own nick, art excluded) + sent-ledger; dedupe; commands,
  bot invocations, url-only, quoted, art, paste-length excluded.
  stored `<LOG_DIR>/complete-corpus/<user>.ndjson` 0600 outside
  git, cap 20000 docs/user, counts only in logs. refresh:
  startup (async) + hourly + on opt-in + on-send append at the
  f33 ack seam. live counts dec 16: oz 300, tacitus 13 (ec2
  archive dec 2-16 is the bound).
- retrieval: in-daemon tf-idf inverted index (compact int32
  postings), tail-weighted query tokens, phrase-containment
  bonus; top-4 few-shot examples. exact-prefix corpus
  continuation is the retrieval fallback when the model leg
  times out/down. confidence-gated trim: short or
  retrieval-agreeing completions ship whole, else first word.
- model leg: daemon (ec2 api host) -> `https://cloud.
  casuconsulto.click/harness` (cloud caddy leg, source-ip locked
  to the api host, same leg the relay uses; daemon does not use
  the public relay route or its deck caps) -> 343-harness
  loopback on cloudzy -> lenovo ollama over tailnet. explicit
  model `lfm2:latest` (`BOWNSER_COMPLETE_MODEL`), never autopick;
  cloud-namespaced model ids refused in code. harness never
  exposed publicly by this feature.
- latency, measured live dec 16 (tacitus opt-in, 20 calls):
  model leg 1.2-4.2s raw; at the spec'd 800ms cap 0/20 landed.
  code default stays 800ms; ec2 `.env` sets
  `BOWNSER_COMPLETE_TIMEOUT_MS=2000` (documented deviation):
  7/20 model completions landed (successful p50 ~1.28s, min
  523ms), 13/20 empty at cap, p50 overall 2001ms. perceived
  ~300ms budget is not met by this path today; ghost is
  pause-triggered and stale-dropped client-side. oz eyeball
  decides whether 2s ghost feel is acceptable or the cap/model
  path changes (warmup ping, streaming, smaller/faster model
  are the named levers, none built).
- deployed: daemon a983f7c on ec2, brain restart only (holder
  pid unchanged, irc presence never dropped; split mode was
  already live at de31f39). rollback binaries
  bownser.bak-de31f39-pre-f34 + .env.bak-pre-f34 on ec2.
  verified: public unauthed 401, oz+tacitus connected, oz prefs
  default off + disabled completion, tacitus opt-in persisted,
  cross-user 403 live. no channel sends as proof.
- hardchats ghost ui 44cad89: preview token
  hardchats-p76l5mfthfsa4e4vis4jfhkdgi verified live via driver,
  switch untouched (preview/dev; canonical serves preview ui).
  mirror-render ghost, debounce 150ms, abort+seq guard, tab
  accept, esc sticks, accept chip for phone, settings toggle.
  oz eyeball owed: desktop tab feel, phone chip + mirror
  alignment/wrapping, opt-in flow, ghost latency feel.

### f34 slice 2 whole-reply suggestion (built + DEPLOYED dec 16 2026)

- `POST /complete {conversation, prefix, mode:"reply"}` ->
  `{ok, completion, source: model|none, reason?}`. one whole
  suggested reply for an empty/near-empty composer (seed prefix
  <= 40 chars, kept in the returned reply; conversation
  required). same auth/opt-in/kill/cross-user rules as inline;
  reply is write-side (`authorizeConversation`), so oz's
  read-only tacitus view cannot mint suggestions as tacitus.
  rate: shared 300/min bucket plus a reply sub-cap 30/min
  (each press holds the model for seconds). not ledgered,
  never sends.
- context decision: server-side, never a client transcript
  (fabricable/stale/cross-user, zero gain — the daemon holds
  the authoritative tail). client sends only
  {conversation, prefix, mode}; a body `context` field is
  ignored. context = last 12 privmsg/action lines merged from
  the recent ring + archive history (archive covers a fresh
  brain restart — proven live, ring was empty — ring covers
  archive lag), deduped by ts/nick/text, art/state rows
  dropped, own lines marked by echo or configured nick,
  channel topic included. no other-party line = empty
  `reason:"no_context"`, model not called.
- retrieval/generation: tf-idf query = recent other-party
  text + topic, top-4 own messages as voice examples (same
  index as ghost), explicit `lfm2:latest` only, 64-token
  budget, one line, trim gate (quotes/label stripped,
  320 chars / 48 words cap, seed restored). prompt says write
  a new message, do not repeat an example verbatim (live:
  tacitus's 13-doc corpus echoed an example until nudged).
  timeout/down/no-model = empty, no retrieval fallback — a
  verbatim past message is not a reply to this conversation.
- timeout: `BOWNSER_COMPLETE_REPLY_TIMEOUT_MS`, code default
  6000 (no ec2 `.env` override needed). harness http client
  timeout is a 15s hang backstop; at 5s it silently ate the
  reply cap's last second (two live empties at ~5005ms).
- latency, measured live dec 16 (tacitus opt-in,
  #hardchats-test context, no sends): first 10 at the 5s
  client cap 8/10 landed, p50 755ms; after the backstop fix
  10/10 landed, min 542ms p50 614ms max 5327ms (cold first
  call); after the prompt nudge 5/5, 568-1090ms, no verbatim
  corpus doc. warm presses are sub-second; cold/model-busy
  presses run to the 6s cap and answer empty past it.
- deployed: daemon aa14a3f on ec2 (4b8ca4d config, d325f7b
  complete pkg, 03ae907 endpoint, f8dd8fb http timeout,
  aa14a3f prompt), brain restarts only, holder pid 1198027
  unchanged across all three, irc presence never dropped.
  rollback bownser.bak-7ef32a7-pre-f34s2 (+
  .bak-03ae907-pre-httptimeout). verified live: public
  unauthed 401, tacitus prefs enabled + status connected
  version aa14a3f, cross-user reply 403, prefs.json shows
  tacitus the only opt-in (oz off, untouched), inline sanity
  still model-sourced. go test ./... green.
- hardchats reply ui cfbde7f: preview token
  hardchats-7btyt6lgaq7zyx75x6hwrkb6oe verified live via
  driver (commit cfbde7f in the token file), switch untouched
  (preview/dev since dec 13). affordance: ✦ reply chip on the
  empty composer (40px tap target) or ctrl+. (ctrl+space
  rejected: macos input-source switching; alt+space is the
  windows window menu). suggestion card overlays above the
  composer, distinct from ghost; loading card with spinner +
  "suggesting a reply… (local model, a few seconds)".
  deliberate accept only: use-reply tap or ctrl+. again —
  tab/enter never accept; esc/typing/×/switch/logout/opt-out
  dismiss + cancel in-flight (abort + seq guard). empty
  result is an honest card with the reason in plain words.
  npm test green incl. new reply suite 28/28, ghost 28/28.
  note: canonical-host curl currently serves older static
  (no ghost/reply markup) despite switch=preview — preview
  host is the verified surface; canonical routing is a
  pre-existing question, not touched here.
  oz eyeball owed: chip discoverability on phone, card
  placement vs keyboard, ctrl+. feel, suggestion quality in
  oz voice (300-doc corpus), cold-press wait feel.

### f34 slice 3 lora assessment + pipeline (dec 16 2026, not trained)

- verdict: feasible on the lenovo (ryzen 5 5500u 6c/12t, 40gb,
  vega igpu shared, cpu-only) inside ~2h, but ollama cannot
  serve an lfm2 lora adapter: safetensors ADAPTER only ever
  covered llama/mistral/gemma, and ollama >=0.34.1 removed
  ADAPTER entirely. serving route is merged gguf:
  peft train -> merge -> llama.cpp convert_hf_to_gguf (lfm2 arch
  supported) -> llama-quantize Q8_0 -> `ollama create lfm2-oz`,
  explicit `BOWNSER_COMPLETE_MODEL=lfm2-oz:latest`, rollback =
  flip back. merged weights are corpus-derived, lenovo-only.
- corpus: oz 300 docs is a style nudge, not a voice transplant;
  retrieval+few-shot stays load-bearing. no deeper scrollback
  exists (cloudzy logs/irc-*.ndjson starts 2026-12-02); growth
  ~21 kept docs/day, ~1k docs in ~5 weeks for a stabler shift.
- pipeline built in go/tools/complete-lora/ (prep.py corpus
  export -> prompt/plain/holdout jsonl, train_lora.py cpu peft
  + dry-run/benchmark/merge, Modelfile.example, requirements,
  synthetic-only tests 6 green). synthetic 300-doc dry-run:
  810 prompt examples, est 65-119min on LFM2-1.2B (700m 38-69,
  350m 19-35); benchmark on lenovo gates the real run. nothing
  trained on real corpus, corpus has not moved; exact oz-run
  steps + ranked options in go/tools/complete-lora/README.md.
  cloud training remains oz-decision stop gate, not needed.

## state store: layout document (built + DEPLOYED dec 16 2026, oz go)

spec go/STATE-STORE.md; schema + render fixtures in
go/state/ (layout.v1.schema.json, fixtures/layout/*.json —
pinned/regular/nav exact sequences, both clients test
against them). daemon step 1 of the sequencing; la.irc and
hardchats clients not built yet, nothing visible changed.

- `GET /state/layout` -> `{ok, rev, doc}`; never written =
  `rev:0, doc:null`. own-user doc; read-only view (`?user=`)
  returns the *viewing* user's layout. machine token may
  read any user (`?user=`), mcp token reads as its user.
- `PUT /state/layout {base_rev, doc, client}` -> `{ok, rev}`;
  stale `base_rev` -> `409 {ok:false, rev, doc}` (server doc
  included, re-render from it, no merge); schema/model
  violation -> `422 {ok:false, error}` naming the rule
  (duplicate home, wrong-tree entry, group pinned+in-order,
  bucket missing/foreign, caps doc 64KiB / 100 groups /
  1000 entry ids / group name 64). legacy
  `irc:<server>:<target>` ids normalize to the default
  account on write. unknown fields preserved. `client` is a
  required short self-label (`la.irc`, `hardchats-web`),
  recorded + echoed, not an identity. machine/mcp writes
  403 (operator tooling is not a ui; deck gets its own
  scoped token acting as oz, not the mcp token). writes
  60/min/user own bucket, cors PUT allowed.
- model: v1 doc, two trees (rooms/dms) that never interleave,
  type_order swaps blocks wholesale, pinned partitioned by
  type, typed flat groups (`g-` opaque ids, unique across
  trees, empty groups persist), derived `$rooms`/`$dms`
  buckets in order, bucket list = internal order with
  unlisted derived members appending in daemon order,
  unknown ids kept. collapsed/selected/scroll stay
  per-client. render algorithm + alt+up/down nav order in
  STATE-STORE.md; reference implementation
  internal/statestore.Render.
- ws: accepted write fans out to the owner's sockets
  `{type:"state", name:"layout", rev, doc, client, seq}`
  (admin mirror does not include state; originating client
  ignores its own rev echo). `hello` and resume-gap
  `resync` carry `state:{layout:{rev,doc}}`. note the wire
  name collision kept for compat: send_state envelopes carry
  `state:"queued"|"sent"`, hello/resync carry the object —
  switch on envelope type.
- storage: `logs/state/<user>/layout.json` on ec2
  (`<LOG_DIR>/state`, `BOWNSER_STATE_DIR` override), atomic
  rename + fsync, 0600, rev+client+updated_at in the file.
  corrupt file = 500 + log, never silently reset. sqlite
  `state_docs` table is the named future shape, same api.
- deployed: daemon dc1e16f on ec2 (dc4f8f3 statestore +
  fixtures, dc1e16f api/ws wiring; go test ./... 16 packages
  green), brain restarts only, holder pid 1198027 unchanged,
  irc presence never dropped, no irc messages sent. rollback
  bownser.bak-eab4187-pre-statestore (+ .env/users/units
  backups beside it); rollback = restore binary + restart
  brain (state files are additive, old binary ignores them).
  verified live: public unauthed GET/PUT 401; mcp GET rev0
  doc null + PUT 403; tacitus PUT invalid 422, stale 409,
  valid rev1, GET doc round-trip, file 0600 — test doc then
  removed and brain restarted, both users back to rev0
  doc null (first real write is a client's). status version
  dc1e16f, oz+tacitus connected, NRestarts=0. machine token
  is not configured on ec2, so machine read/write-refusal is
  contract-test proof only.
- oz eyeball owed: none for the daemon step (invisible);
  the deck client build is the next surface.

## passkey login (built + DEPLOYED dec 17 2026, oz "passkey everywhere")

webauthn alternative to the passcode minting the SAME session
(issueSession: same token shape, cookie, body). passcode stays
fallback + enrollment bootstrap. verifier adapted from
local-agent/webauthn.go (hand-rolled stdlib, checks unweakened:
clientData type/challenge/origin exact, rpIdHash, UP+UV,
signCount clone refusal; ES256/EdDSA/RS256; attestation none +
packed self only, x5c refuses).

- dec 20 2026 cross-device shape (oz rule: passkeys are one
  credential everywhere): rp_id = apex `casuconsulto.click` for
  every new enrollment, `resident_key: required` +
  `require_resident_key: true` (discoverable/synced, was
  preferred), transports `[internal, hybrid]` preserved
  end-to-end — enroll body carries `getTransports()` into the
  registry (`rp_id` + `transports` per credential, unioned with
  the pair, junk filtered), allow/exclude descriptors always
  carry them. dropping hybrid was why a desktop-enrolled
  passkey never offered the phone-qr path. registry stays
  beside `users.json` on ec2 — the shared store other surfaces
  use is not reachable from here, so same options shape instead
  of a shared store.
- rp migration compat: the credential oz enrolled dec 17-20 is
  bound to the old narrow rp `hardchats.casuconsulto.click` and
  cannot answer an apex ceremony. registry entries without
  `rp_id` are that legacy shape; login options stay on the
  legacy rp while only legacy credentials exist and flip to
  the apex automatically on the first apex enrollment; legacy
  assertions keep verifying against their own rp after the
  flip (cached old client). no forced re-enroll, nothing
  breaks — but a platform-bound desktop passkey that never
  synced still cannot appear on the phone: one synced
  enrollment from the phone (passcode login there first) is
  the fix, and that one passkey then covers everywhere. ui
  copy in hardchats says exactly that (no per-device copy).
- origins: `https://hardchats.casuconsulto.click` +
  `https://hardchats.preview.casuconsulto.click` (apex rp makes
  preview ceremonies valid; other sibling subdomains refuse).
  `BOWNSER_PASSKEY_RP_ID`/`_ORIGIN` override for dev only;
  changing rp_id orphans enrolled keys.
- `POST /auth/passkey/options` -> `{ok, challenge, rp_id,
  allow_credentials[{id,type,transports}], timeout,
  user_verification, count, legacy_count}` (b64url).
  allow_credentials lists only credentials for the advertised
  rp_id. count/legacy_count let the ui distinguish the synced
  apex shape from the old platform-bound one.
- `POST /auth/passkey {credential_id, client_data_json,
  authenticator_data, signature}` -> session response identical
  to `POST /auth`. challenges single-use (burned on any attempt),
  5min ttl, purpose-bound; auth rate-limit bucket.
- `POST /auth/passkey/enroll/options` + `/auth/passkey/enroll
  {credential_id, attestation_object, client_data_json,
  transports}` gated by live session bearer or `{passcode}` in
  body (bootstrap); machine/mcp/user tokens cannot enroll.
  exclude_credentials lists only apex-rp credentials, so a
  legacy credential never blocks its apex replacement on the
  same authenticator.
- registry `passkeys.json` beside `users.json`
  (`BOWNSER_PASSKEY_FILE` override, `off` disables), 0600,
  atomic rename+fsync, loose perms/corrupt = refuse, never
  silent reset. public keys only.
- `GET /auth/passkey/status` -> `{ok, count, legacy_count,
  user, rp_id}`, session-gated, own counts only.
- dec 18 2026 audit: the sibling hardchats slice had built a
  second design (kv verifier, rp `casuconsulto.click`) — collision,
  retired there; this registry is the one design for irc.
  hardchats client runs ceremonies here directly and adopts
  the minted session as its ui cookie (`POST /api/bouncer/passkey/
  session`); dec 20 the client also forces residentKey required
  + [internal, hybrid] around the server options, so the shape
  holds even against a stale server.

## outbox long-poll + relay sqlite store (built + DEPLOYED dec 18 2026, sweep item 8)

- daemon: outbox loop holds `GET /outbox?wait=25` (client
  timeout 40s, dedicated connection unchanged); empty-held
  re-issues at once, items drain at once, a short-answering
  host (pre-long-poll relay / kv-rest fallback) drops to the
  dec 11 activity cadence (300ms fast, ramp to 2.5s idle) so
  deploy order never matters and nothing gets hammered.
  `OUTBOX_POLL_MS` is now only that fallback's fast interval.
- relay (hardchats repo 56a2fc5): loopback upstash-rest shim +
  kv.json retired; handlers use direct sqlite
  (`api/bouncer/_store.js`, `HARDCHATS_DB_FILE`) in-process,
  pipeline = one transaction, generation wakeup is the push.
  first open imported legacy kv.json (23 keys / 1027 items
  live); kv.json + timestamped backups stay on the box.
  rollback: `_store.js export` to json, unset
  `HARDCHATS_DB_FILE`, redeploy previous relay via driver.
- deployed: relay via driver hardchats-relay service channel
  (token verified live, status 401 checks ok), daemon
  fdce0f6 brain restart only, holder pid 1272836 unchanged,
  rollback `bownser.bak-cff5df4-pre-outbox-longpoll`.
  verified live: relay long-poll peek held 3.03s for wait=3
  empty; brain journal `outbox long-poll wait=25s`; one full
  25s cycle with zero error lines; store integrity ok, push
  subs 3 preserved, outbox depth 0, daemon heartbeat fresh;
  hardchats / 200, bouncer status + bownser health + ws
  unauth 401. no proof send (oz-nick send needs oz's ask;
  wake path proven in hardchats tests, 315ms send->wake).
  go test ./... 16 packages green; hardchats store-outbox
  28/28 + router 4/4 (theme-selector failure pre-existing on
  clean tree, unrelated).
- vercel.json/middleware.js deleted from hardchats repo;
  registry deploy_set still lists them — deploy-budget tree
  was dirty from a parallel lane, so the 2-line removal is
  owed once that tree is clean. service/preview sync sets
  never included them; only the retired prod channel did.
