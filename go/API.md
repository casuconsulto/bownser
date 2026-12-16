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
