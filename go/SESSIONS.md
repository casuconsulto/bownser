# sessions + holder/brain — uniform accounts, reload without disconnect

status: spec. clients and api contract unchanged except where
noted. companion: STATE-STORE.md (separate feature).

## model

- an **account** is a named irc identity. an account has one or
  more **server sessions** (account × server). every session is
  built, supervised, persisted, and torn down by the same code
  path. there is no primary session and no child session.
- the daemon process owns sessions; it is not itself a session.
- per-session state is uniform: membership/topic state, ui
  conversation list, archive namespace, send queue, join/part
  channel set, reconnect supervision, strict-nick behavior.
  differences between accounts are config values, never code
  paths.
- **admin** is an account role, not a session kind. admin
  accounts may: flip other accounts' enabled state (kill
  switch), read other accounts' conversations read-only, and
  act through passcode/mcp api auth (below). admin confers no
  irc-session mechanics.
- conversation ids stay `irc:<account>:<server>:<channel>`.
  legacy ids `irc:<server>:<channel>` resolve to the configured
  default account's session on that server during migration.

## account config

accounts live in one file (json, 0600, outside git),
`BOWNSER_USERS_FILE`. shape extends the current users file:

```json
{"users":[
  {"name":"oz","admin":true,"enabled":true,
   "api_token_env":"OZ_BOWNSER_API_TOKEN",
   "kv_bridge":true,
   "servers":[{"name":"ircd.chat","host":"ircd.chat","port":6697,
     "tls":true,"nick":"oz","user":"oz","realname":"oz",
     "sasl_user":"oz","sasl_pass_env":"IRC_SASL_PASS",
     "strict_nick":false,"log_dir":"<current LOG_DIR value>",
     "channels":["#tcpdirect","#casuconsulto","#hardchats-test"]}]},
  {"name":"tacitus","enabled":true,
   "api_token_env":"TACITUS_BOWNSER_TOKEN",
   "servers":[{"name":"ircd.chat","host":"ircd.chat","port":6697,
     "tls":true,"nick":"tacitus","user":"tacitus",
     "realname":"tacitus","sasl_user":"tacitus",
     "sasl_pass_env":"TACITUS_SASL_PASS",
     "channels":["#tcpdirect","#casuconsulto","#hardchats-test"]}]}
]}
```

rules:

- `admin` defaults false. at least one admin account is
  required for passcode/mcp auth and the kill switch; zero
  admins logs loudly and those surfaces refuse.
- secret fields accept a literal value (`sasl_pass`,
  `nickserv_pass`, `api_token`, current shape) or an env
  reference (`sasl_pass_env`, `nickserv_pass_env`,
  `api_token_env`) naming a variable in the daemon env/.env.
  both set = config error, file refused. env reference to an
  unset variable = that credential is empty, logged by name.
- `strict_nick` defaults true (nick collision or sasl failure
  is fatal for the session, no alt nick, no unidentified join).
  false preserves alt-nick fallback. per server.
- `kv_bridge` defaults false. true enables the legacy kv
  surfaces for that account (ingest posts, outbox polling,
  /ai shim, /np). it is a per-account opt-in, not an identity.
- `enabled:false` = configured, no connection. kill switch
  flips this in the file, for any account, admin-only, and an
  admin cannot disable itself.
- join/part updates the session's channel set and persists it
  to this file for every account, atomically (temp+rename,
  0600, re-parse before install). reconnect and restart rejoin
  exactly the persisted set.
- unknown fields are refused (current behavior). duplicate
  account names, duplicate server names per account, and bad
  names are refused (current behavior).

daemon-level env keeps only daemon settings: api listen/auth
family (`BOWNSER_API_LISTEN`, `BOUNCER_UI_PASSCODE_HASH`,
`BOUNCER_UI_SECRET`, `BOWNSER_API_TOKEN`, `BOWNSER_MCP_TOKEN`,
`BOWNSER_API_TRUST_PROXY`), archive (`BOWNSER_ARCHIVE_BASE`,
`ARCHIVE_TOKEN`), journal/ledger paths and caps, log dir, kv
kill switches, burst/art settings, users file path. per-account
irc keys (`IRC_SERVER`, `IRC_PORT`, `IRC_TLS`, `IRC_NICK`,
`IRC_USER`, `IRC_REALNAME`, `IRC_SASL_USER`, `IRC_SASL_PASS`,
`IRC_CHANNELS`) are migration input only (below).

api auth mapping:

- passcode session acts as `BOWNSER_PASSCODE_USER` if set, else
  the first admin account. that account must exist and be
  admin, else passcode auth refuses.
- mcp token acts as `BOWNSER_MCP_USER` if set, else the
  passcode user.
- per-account api tokens act as their account only.
- machine token is operator tooling: all reads, kill switch,
  no ui sends.
- cross-account writes are 403. cross-account reads are
  admin/machine only and read-only.

## migration (config)

1. if the legacy flat irc env keys are present and no account
   named `BOWNSER_PRIMARY_USER` (default `oz`) exists in the
   accounts file, synthesize that account in memory from the
   env keys: admin true, kv_bridge true, strict_nick false,
   channels from `IRC_CHANNELS`. log the synthesis by name.
2. if the account exists in the file, the file wins; legacy
   keys are ignored and logged as ignored. this is the cutover
   switch: adding the account entry flips the source.
3. `BOWNSER_PRIMARY_USER` is read only for step 1 and legacy-id
   resolution. `BOWNSER_DEFAULT_USER` (default: passcode user)
   names the legacy-id account once env synthesis is gone.
4. removing the legacy keys after cutover changes nothing.
   synthesis with no legacy keys and no account entry = no
   sessions, api still serves, logged loudly.

## holder / brain split

two processes, one binary:

- `bownser holder` — connection holder. owns, per session: irc
  socket + tls, registration (cap/sasl/nickserv), ping/pong,
  line framing, reconnect supervision with backoff, auto-join
  of the persisted channel set, outbound line pacing, inbound
  line buffering while no brain is attached. reads the
  accounts file. changes rarely.
- `bownser run` — brain. owns: api + ws fan-out, channel
  state, archive/ndjson, commands and slash handling, send
  queue + outbox journal + sent-ledger, ui conversation lists,
  mark-read, layout/state documents. holds no irc sockets.
- `bownser run` with no holder socket configured runs an
  embedded holder in-process (single-process mode, current
  deploy shape, rollback path). the session transport is one
  interface with two implementations: in-process and
  local-socket. behavior is identical; only process topology
  differs.

deploy with split: restart brain only. irc connections,
channel membership, and nick presence do not drop. holder
restart still drops irc (rare, scheduled, same as today).

### holder protocol

unix socket, path `BOWNSER_HOLDER_SOCKET`, ndjson frames
(max 1MiB), socket file 0600, same user. no auth tokens on
the socket; filesystem perms are the boundary, same as the
accounts file. one brain attached at a time: a new `hello`
fences (closes) the previous brain connection. protocol
version in both hellos; holder accepts brain proto n and
n-1, refuses older with a named error.

the brain is the sole writer of the accounts file. join/part
and kill-switch flips persist brain-side first, then push
`set_account` to the holder. the holder re-reads the file at
boot only. adding a new account therefore requires a holder
restart in this phase; channel/enabled changes to existing
accounts do not.

holder → brain:

- `hello` {proto, holder_version, holder_boot_id,
  sessions:[{account, server, nick, connected, registered,
  enabled, fatal, joined_channels, conn_gen, newest_seq,
  oldest_seq}], sent_req_ids:[...]} on attach. sent_req_ids
  is the recent window of outbound request ids already
  written to the wire, so a brain that died between wire
  write and journal ack does not resend.
- `line` {account, server, seq, ts_recv, raw} — one inbound
  irc line, raw as received, including cap/sasl/001/433
  lines. seq is monotonic per session. ts_recv is holder
  receive time; the brain stamps it onto the parsed event so
  replay does not corrupt archive ordering. event ids derive
  deterministically from (holder_boot_id, account, server,
  seq), so replay after a brain crash dedupes.
- `state` {account, server, conn_gen, connected, registered,
  nick, fatal, joined_channels, reason} on connection change.
  joined_channels is the holder's actual set, from its own
  join/part/kick echoes.
- `gap` {account, server, from_seq, to_seq, dropped} when the
  inbound ring overflowed while no brain was attached. loss
  is named, never silent.
- `send_result` {req_id, ok, error} after the wire write or
  refusal, so send-queue ack/echo/ledger semantics keep
  their meaning. no fixed timeout: pacing backlog can
  legitimately take minutes.
- `pong` heartbeat reply; `error` {message} for refused
  frames.

brain → holder:

- `hello` {proto, brain_version, acked:{account@server:seq}}
  — holder replays buffered lines with seq > acked per
  session, in order, then live. acked is the brain's
  persisted watermark, keyed by holder_boot_id; a new boot
  id resets it.
- `ack` {account, server, seq} cumulative, batched. ack
  means the event was fully handled, archive append included.
- `send` {req_id, account, server, raw} — queue one outbound
  line, paced holder-side per session. req_id is the outbox
  journal item id where one exists. raw `QUIT`, `SQUIT`, and
  `AUTHENTICATE` are refused; disconnect is `set_account`.
- `set_account` {account, server, enabled, desired_channels}
  — kill switch and desired channel set push-down. holder
  connects/disconnects and joins/parts to match.
- `refresh` {account, server} — holder expands to `NAMES` +
  `TOPIC` per actually-joined channel through the pacer,
  coalescing duplicates. replies arrive as ordinary `line`s.
- `ping` heartbeat.

buffering: per session, last N inbound lines (default 10000,
`BOWNSER_HOLDER_BUFFER`) and ~8MiB, whichever binds first,
drop-oldest with `gap` accounting. the holder never blocks
irc reads on the brain. outbound lines queued while brain is
down: none new — brain owns the send queue and journal;
holder pacing holds only lines already handed over and
drains them with no brain attached. partial irc line at eof
is discarded; inbound line length is capped.

brain reconnect rebuild:

1. hello snapshot; apply replayed lines through the same
   event path as live lines, in seq order.
2. `refresh` every session; membership and topics rebuild
   from NAMES/TOPIC replies. no rejoin, no quit/join flap.
   the brain resets names staging on the first 353 of a
   refresh before committing 366.
3. pending sends resume from the outbox journal, minus
   req_ids the holder already wrote (sent_req_ids window).
4. ws clients resync through the existing hello/resync
   envelopes; ws seq may reset, clients already handle it.
   the recent-message ring is in-memory and refills live.

failure rules:

- holder down, brain up: api serves reads from last state,
  status reports sessions disconnected, sends queue in the
  journal. brain reattaches when the holder returns.
- brain down, holder up: irc stays connected, ping/pong
  continues, inbound buffers, pacing drains. brain down
  longer than the buffer: `gap` names the lost range,
  membership heals via refresh, privmsg loss in the gap is
  real and surfaced in status/log.
- both down: current behavior (full reconnect, rejoin
  persisted channels).
- malformed protocol frame: log + drop the frame, never
  crash either process.

systemd: `bouncer-holder.service` + `bouncer-brain.service`
in deploy/, brain `After=`/`Wants=` holder, holder restart
policy conservative (it is the stable half). single-process
unit stays for rollback.

## sequencing

1. session unification in-process: uniform session type,
   account config + admin role + env synthesis migration,
   uniform join/part persistence. contract tests: ids, auth,
   403s, kill switch, ledger, journal, ws.
2. transport seam: session io behind the holder interface,
   in-process implementation, behavior unchanged.
3. holder process + socket protocol + buffering/replay +
   NAMES refresh. test: fake irc server, brain restart
   mid-session, connection and membership survive, buffered
   lines replay exactly once into state.
4. deploy runbook execution is a separate go: config migration
   on the box, split units, verification, rollback.

## deploy runbook (execution separate)

names only; no secret values in git, chat, or logs.

1. back up on the box: current binary, `.env`, users file,
   systemd units. record current versions + `NRestarts`.
2. install the new binary first, without restarting yet: the
   old binary refuses the new users-file fields, so no restart
   may land between the config edit and the new binary.
3. add the oz account entry to the users file (admin,
   kv_bridge true, strict_nick false, channels incl.
   #tcpdirect/#casuconsulto/#hardchats-test, secret env
   references pointing at existing env var names only — do not
   invent an api_token_env name). two fields must match the
   legacy synthesis exactly or state orphans: server `name`
   equals the current `IRC_SERVER` value (conversation ids
   embed it), and `log_dir` equals the current `LOG_DIR` value
   (the synthesized account archives there; omitting it moves
   oz to `users/oz/<server>` and strands history/ui state).
   keep legacy env keys in place for rollback.
4. restart daemon (single-process mode
   first). verify: both sessions connected, user counts per
   channel (oz present in #casuconsulto and #hardchats-test,
   not 0), topic present, send/receive in #hardchats-test,
   pre-migration history still readable for oz (log_dir match
   proof), kill switch flips tacitus off/on, `NRestarts` stable.
5. split mode: install holder+brain units, stop
   single-process unit, start holder, start brain. verify as
   step 4, then restart brain only and verify irc presence
   never dropped (no quit/join in channel, user list intact,
   buffered message during brain downtime delivered).
6. rollback: stop split units, restore previous binary + unit,
   restart. config additions are backward-compatible (unknown
   fields are refused by old binary — restore backed-up users
   file too if rolling back past step 3).
7. after a stable window: remove legacy flat irc env keys.

## open questions

- holder buffer default 10000 lines / ~8MiB per session:
  enough for a brain deploy plus a slow rollback; revisit
  with real line rates.
- dynamic account add without holder restart: not in this
  phase; channel/enabled changes to existing accounts are
  live via `set_account`.
- holder-originated irc PING / read deadline for half-open
  tcp detection: behavior change, separate call.
- per-account kv_bridge retirement date is a separate call;
  the flag exists so the surfaces can die per account.
