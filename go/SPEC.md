# bownser in go — spec v0

status: spec, dec 13 2026. spec means build: this document is the start
of the project, not a capture step. open questions get answered by
building and amended here as the build teaches.

## the ask, in order (oz, dec 13 2026)

1. **right now: move the bouncer over to go.** the existing python
   bownser daemon, ported faithfully, running the same job on the box.
2. **then messenger integration.** a lean custom facebook messenger
   interface oz can keep running instead of meta's thing, integrated
   into the go daemon rather than as a separate app.
3. **then other chat interfaces where possible.** matrix (client
   backend first; hosting a homeserver is a later, separate question),
   a bubbletea tui, whatever else fits the shape.

go is a standing preference, not just this project's tax (oz, dec 13):
more things in go, a better intermediate between scripted languages
and rust, faster builds, arguably-to-actually faster than scripting
languages. rust stays for audio/dsp/glitch-core/native-gui, python for
scripts and prototypes, js for web.

## decisions (oz)

- go core daemon; bubbletea for the tui when the tui slice comes.
- sequence above is fixed: bouncer port -> messenger -> other
  interfaces. no cathedral before the port proves out. amended
  dec 14: phase 1.5 (api + pubsub) and phase 4 (multi-user,
  tacitus identity) slot between the port and messenger — phase 4
  after 1.5, before messenger (oz, dec 14 ~21:54 cst). messenger
  and other interfaces follow in the order above.
- a matrix homeserver is wanted "at some point", feasibility
  permitting; matrix work is useful regardless of the homeserver.
- port means port: faithful recreation of the original in features
  and content. no port shortcut that changes how the tool worked.
- discussion first governed getting here; this spec is the formalized
  shape, so building starts from it without a second go.
- **phase 1.5 (oz, dec 13 ~18:02-18:04 cst): bownser serves its own
  api on the api host, with bidirectional pubsub.** the kv ingest/
  outbox detour existed because vercel was the only public surface;
  that constraint is gone. granular endpoints (user lists, user
  modes, channel lists), daemon publishes updates to clients,
  clients publish messages/control events back. sequenced after
  cutover, before messenger, so messenger lands on the bus instead
  of building its delivery path twice. not inside phase 1: the
  port's value is byte-shape parity, and changing the contract
  mid-port destroys the shadow-run comparison.
- outbox semantics are load-bearing (oz, dec 13): the persistent
  queue (survives daemon restart, unsent redelivers, ack after
  send) carries into phase 1.5 as a designed component, not an
  accident of kv.
- auth surface growing is fine (oz, dec 13), and every request/
  connection is signed or authenticated: nobody pegs the api with
  bogus requests. no unauthenticated endpoint, including pubsub
  subscribe.
- framing (oz, dec 13): this is slowly becoming a general-purpose
  irc bouncer with stylistic additions oz specifically wanted.
  general where it's free, bespoke where oz asked.
- multiple irc servers (oz, dec 13 ~18:21 cst): wanted. design
  consequence taken now, build later: conversation ids in the
  phase 1.5 api/pubsub are namespaced from day one
  (`irc:<server>:<channel>`, `messenger:<id>`, `matrix:<id>`,
  `discord:<id>`) so multi-server and later backends are additive,
  not a migration. amended dec 14 ~21:54 cst (oz): f25 (multi-
  server) folds into f27 (multi-user) — supervisor keyed
  (user, server) from the start, oz is user one, conversation ids
  land in final shape `irc:<user>:<server>:<channel>` once. no
  intermediate single-user multi-server shape, no double namespace
  migration.
- discord backend someday (oz, dec 13 ~18:21 cst): "connect to
  discord somehow some day lol." someday means someday — after
  messenger, route decided then (f26).
- pubsub should make the web ui more sophisticated/capable (oz,
  dec 13 ~18:18 cst). capability list under f24; transport parity
  first, capabilities as ranked slices after, hardchats stays lean.

## ground truth (verified dec 13 2026)

### the python daemon today

- repo ozmos343/bownser, github @ 28efe07 (dec 12). **github is not
  the source of truth.** the live daemon runs from
  `/srv/projects/bownser` on the cloudzy box, which carries unpushed
  commits github does not have (the box has no github auth): the
  `/ai` command + bidipoqo chaining, the ansi repeated-char rule
  (f52b506), the art shadow model, archive service work, readme
  updates. python suite on the box: 150/150 at last recorded run; inventory dec 13 counts 157 test methods in 16 files (see go/INVENTORY.md). github clone: 56 test
  methods, ~2,300 lines of daemon across `bouncer/` + `main.py`.
  **build step 0 is inventorying the box checkout and getting it
  synced to github; the port is from the box source, never from the
  stale github copy.** amendment dec 13: inventory done
  (go/INVENTORY.md, read-only); the sync itself is blocked on oz's
  explicit go-ahead after an execution-risk check flagged the box
  repo content. box head 23963aa, api-base default already cut over
  to hardchats.casuconsulto.click, OUTBOX_POLL_MS default 300,
  archive service is archive_service.py + archive_index.py
  (sqlite/fts5, 127.0.0.1:8014, bearer token), plus a kv prune
  tool/timer the spec did not know about.
- shape: stdlib-only python 3.11+, one `.env`, systemd `bouncer`
  service on the cloudzy box (1gb ram, 1 vcpu, ~515mb available
  post-hardening, 2gb swap; bouncer capped 48/80mb, oom-protected).
  an `archive` service (scrollback/search, ~17mb) runs beside it.
- what it does (github copy; box copy is a superset):
  - persistent irc connection: tls+sni, sasl plain, nickserv,
    ping/pong, auto-join, reconnect with exponential backoff + jitter
    (1s -> 60s, reset after 30s stable), 30s heartbeat status ingest.
  - inbound: privmsg/notice/join/part/quit/nick/topic/mode capture,
    per-channel membership state (op/hop/voice, joins/parts, names
    353/366) feeding users snapshots, dm conversations.
  - burst detection + ansi/ascii art collapsing (1.5s window, summary
    event with capped raw `art_lines`, raw events preserved in local
    daily ndjson), plus the shadow logistic model logging
    disagreements (rules still decide).
  - ingest: batched `POST /ingest` (300ms flush), bounded retry
    buffer (5,000, drop-oldest under sustained outage).
  - outbound: `GET /outbox` polling with adaptive idle backoff,
    `POST /ack`, send pacing (700ms default), multiline splitting,
    crlf/null injection sanitization, kinds privmsg/action/join/
    part/raw, echo mirror into ingest.
  - `/ai` command: intercepted daemon-side, submitted to bidipoqo
    with origin `hardchats` and native chaining; reply posted back.
  - cold archival: daily ndjson `logs/irc-YYYY-MM-DD.ndjson`,
    optional drive flush; archive service indexes scrollback/search
    in sqlite.
  - graceful shutdown: drain send queue, final ingest flush,
    `QUIT :Bouncer disconnecting`.
  - config: env/`.env`, keys `IRC_*`, `BOUNCER_API_BASE`,
    `BOUNCER_API_TOKEN`, `INGEST_FLUSH_MS`, `OUTBOX_POLL_MS`,
    `MAX_INGEST_BUFFER_SIZE`, `IRC_SEND_DELAY_MS`, `BURST_*`,
    `ARCHIVE_*`, `LOG_DIR`, plus box-only additions to inventory.
- the web half is no longer in this repo's deploy path: hardchats
  extracted dec 13 to hardchats.casuconsulto.click, own repo
  ozmos343/hardchats, switch on dev. the daemon's api base was cut
  over to it. the daemon<->api contract (`/ingest`, `/outbox`,
  `/ack`, users/status payloads) is the port's compatibility surface:
  **the go daemon must be a drop-in against the live api, byte-shape
  compatible, or the port is not done.**

### messenger (phase 2 ground truth)

- mautrix-meta source verified dec 13 (@ da2e1c8): `pkg/messagix`
  is a separable go library (~30k lines, 124 files) —
  `NewClient(cookies)`, `SetEventHandler`, `Connect` (lightspeed
  websocket), `LoadMessagesPage`, `ExecuteTasks` with typed tasks
  (send/reaction/edit/delete/fetch/mark-read/polls/admin),
  `PrepareE2EEClient` via whatsmeow. `pkg/connector` (~9.8k lines)
  is matrix bridge glue we do not take. small bridgev2 leakage in
  the messenger-lite login + login errors pulls the mautrix lib
  into the dep graph; no homeserver needed. license agpl-3.0: this
  repo's go module becomes agpl when it links messagix (phase 2),
  which is fine and will be stated in the readme then.
- we import messagix pinned; upstream absorbs protocol churn. we do
  not reimplement lightspeed. the python fbchat lineage is dead;
  there is no non-go route to a messenger backend.
- risks, named: own cookie session on oz's real account
  (suspicious-login/session-invalidation/account-flag risk — the
  same risk oz declined dec 13 morning when the prize was only a
  voice-clip bubble; the prize now is a daily interface). fresh-
  login e2ee device registration is currently broken upstream
  (mautrix/meta issue #743, dec 5: icdc fetch 404, encrypted
  threads don't sync, unencrypted work). phase 2 therefore starts
  with a login spike whose outcome gates the rest, and the login
  itself needs oz's explicit go + cookies supplied by him into a
  600-perm file on the box, never git, never chat.

### matrix (phase 3 ground truth)

- synapse does not fit the box (at least 1gb free ram for large
  rooms, plus postgres). tuwunel/continuwuity (rust, single binary,
  embedded rocksdb, ~20-50mb idle) plausibly do, especially
  federation-off/registration-closed as a private bridge hub.
  server name (`@oz:casuconsulto.click`) is permanent once chosen.
- matrix-as-core (homeserver + bridges + tui as matrix client) vs
  bespoke core with matrix as one backend is an open strategic
  fork. this spec builds the bespoke core first, which does not
  foreclose matrix-as-core later; the reverse mostly would.

## proposals (tacitus, unruled unless oz says otherwise)

- go module lives in this repo under `go/`, python daemon untouched
  until cutover parity. one binary, subcommands:
  `bownser run` (daemon), `bownser backend <name>` if backends ever
  split into processes, `bownser version`. static binary, scp to
  box, systemd unit swap is the deploy.
- stdlib-first, mirroring the python daemon's zero-dependency
  virtue where it costs nothing: irc client, http client, config,
  ndjson, burst/ansi, send queue are all stdlib. dependencies
  enter only where they earn it: messagix + whatsmeow (phase 2),
  mautrix client (phase 3), bubbletea (tui slice), a pure-go
  sqlite driver if/when the archive service ports (cgo would break
  the static-binary/cross-compile story; modernc.org/sqlite or
  keep archive python until it matters).
- conversation identity generalizes by protocol prefix, additively:
  irc channels keep their names (`#tcpdirect`), messenger threads
  arrive as `messenger:<thread-id>`, matrix rooms as
  `matrix:<room-id>`. event schema grows optional fields
  (`protocol`, `conversation`, `sender_id`, `attachments`,
  `reactions`, `reply_to`, `edited`) without breaking the live
  api/ui. outbox routing keys off the prefix. this is deliberately
  the smallest generalization that lets phase 2 land in the
  existing hardchats web ui before any tui exists.
- the daemon stays on the box (keep-running is the founding
  requirement); clients attach. cookies/e2ee keys live on the box
  in 600-perm files outside git. that trust call is explicit.
- shadow-run before cutover: go daemon on a test nick in
  `#hardchats-test`, golden-compare its ingest payloads against
  the python daemon's for the same traffic; cutover is a systemd
  unit swap with the python unit retained for rollback.

## feature intake

capture first, test coverage second, development third (tdd process,
dec 13). each feature gets pseudolanguage cases in
`go/tests/spec/*.ptest`, translated to go tests and run red before
the slice that implements it; later slices sit as `pending:` cases
reporting in every run. no feature caseless.

phase 1 — go bouncer port (faithful):
- f1 config: same env/`.env` keys, same defaults, same validation
  failures. a config that ran the python daemon runs the go daemon.
- f2 irc connection: tls+sni, sasl plain, nickserv identify,
  ping/pong, auto-join configured channels, reconnect backoff
  1s->60s + jitter, reset after 30s stable, heartbeat status ingest
  every 30s while connected.
- f3 inbound events: privmsg/notice/join/part/quit/nick/topic/mode
  (+332) captured into the same structured payload shape; leading
  whitespace and irc formatting bytes preserved.
- f4 channel state: membership + op/hop/voice from join/part/quit/
  nick/kick/mode/names; users snapshot payload identical in shape;
  dm conversations tracked.
- f5 burst/ansi: 1.5s window classification with every rule the box
  source has (block art, color floods, dividers, ascii figures,
  repeated-char), summary event + capped `art_lines`, raw events
  to ndjson, shadow model scoring + disagreement log (rules decide).
- f6 ingest: 300ms batch flush, retry buffer 5,000 drop-oldest,
  api failure never stalls the irc socket.
- f7 outbox: adaptive poll backoff, kinds privmsg/action/join/
  part/raw, 700ms pacing, multiline split, crlf/null sanitization,
  ack after send, echo mirror.
- f8 `/ai`: intercept, bidipoqo submit origin `hardchats` + chain,
  reply posted, failure surfaces in-channel. (exact contract from
  box source inventory.) build f8 minimal, shim-shaped where free:
  phase 4 (f30) retires it or demotes it to a deprecated mention
  shim, but it must exist until f28+f30 prove out or parity
  cutover breaks. do not skip it, do not gold-plate it.
- f9 archive: daily ndjson identical naming/format; drive flush if
  configured. archive service port is f9b, decided at inventory.
- f10 shutdown: sigint/sigterm drain + final flush + polite quit.
- f11 operability: structured logs to journal, memory cap honored
  (target: idle rss at or below the python daemon's ~19mb, hard
  ceiling well inside the existing 48/80mb cap), version string,
  deploy = one static binary.

phase 1.5 — bownser api + pubsub (after cutover, before messenger;
feature numbers continue the sequence, order is build order):
provenance tags (audit dec 16 2026, f21-f35): [prov-a] oz exact
words, quote + date. [prov-b] tacitus framing/shape, oz approved
the whole (e.g. build go). [prov-c] tacitus inference/default,
unratified — not an oz rule. [prov-d] oz-attributed ruling known
only in paraphrase (spec/memory), no verbatim quote found — cite
the paraphrase, never as oz's words. untagged design text is
tacitus's. a tag covers the clause it follows.
- f20 api server + auth: bownser serves its own api on the api
  host (routing shape decided at build: api-host proxy to box
  service, same boringness bar as the ssr router path). every
  endpoint and the pubsub connection authenticated/signed; token
  issuance tied to the hardchats passcode family; rate limiting
  so bogus traffic is cheap to refuse. no unauthenticated surface.
- f21 bidirectional pubsub: daemon publishes conversation events,
  presence/users/modes deltas, status; clients publish messages
  and control events (join/part/topic/mode/raw, mark-read).
  reconnect/resume with last-seen event ids; slow consumers
  dropped to resync, never backpressuring the irc socket.
  transport (websocket vs sse+post) decided at build; websocket
  lean, tui (f16) is a subscriber of this same bus.
- f22 persistent outbox queue: sqlite on the box (or kv if it
  earns staying), at-least-once, ack after send, survives daemon
  restart, per-conversation ordering, in-flight dedupe. replaces
  the kv outbox + adaptive polling; the 300ms/2.5s cadence hack
  dies here.
  built dec 14 2026, deployed dec 16 2026 ~02:51 cst with f21
  (oz approved [prov-a: "do the things", dec 16 2026 ~02:36 cst,
  build authorization for the f21-f31 sequence]; record in go/API.md):
  storage decided stdlib append-only journal + snapshot
  compaction instead of sqlite/kv (modernc dep tree / mattn cgo
  break the zero-dep static binary; kv is a network dep for a
  local queue; rationale in internal/outboxstore + go/API.md).
  kv polling stays until f24 web migration — f22 is the queue
  under both transports, cadence hack dies at f24.
- f23 granular read endpoints: conversations, channel list,
  users + modes per channel, history (archive sqlite, paged),
  search, status/health. snapshots-on-request replace
  users-dirty snapshot shipping through ingest.
  built + deployed dec 16 2026 ~03:03 cst (oz "do the things" [prov-a];
  record in go/API.md): history/search proxy the python archive
  service (no sqlite driver; zero-dep static stands), ids as
  opaque query params so f27 shape is additive. users-dirty
  ingest shipping retires at f24, not here — kv contract
  untouched while hardchats ui lives on it.
- f24 hardchats web migration: web ui becomes a client of f20-f23
  (this pulls f19 forward; f19 is superseded). kv demoted to hot
  cache or retired — a decision with evidence at build time, not
  a default. vercel ingest/outbox endpoints retired after parity
  check; rollback = point web ui back at kv path while it exists.
  transport-only parity first (same ui, bus underneath); then ui
  capabilities the bus enables, as ranked slices (oz dec 13: the
  pubsub architecture should let the web ui get more sophisticated
  [prov-d: oz-origin paraphrase, no verbatim found]; tacitus list,
  ranking tacitus's, oz approved writing the list in [prov-b for
  inclusion only], oz re-ranks at build):
  - send states queued -> sent -> echoed from queue lifecycle
    events; failed sends retryable, not vanished.
  - multi-client sync: read markers / open conversation shared
    across phone + laptop via control events.
  - live presence deltas: join/part/nick/mode flips in the users
    panel as they happen, not snapshot swaps.
  - real scrollback + search from archive sqlite, past the
    500-message kv window, live tail resuming after.
  - control surface: join/part/topic/mode/nick from the ui with
    server confirmation; granular connection state (irc down vs
    api down vs queue backed up as distinct states).
  - tacitus presence + mention state (phase 4, f28/f31):
    online/away, last ack, read-only session view. replaces the
    earlier "`/ai` as a job" slice — under the shim ruling `/ai`
    is just a mention, job state is not bownser's to show.
  - unified conversation list across protocols (irc/messenger/
    matrix/discord same composer, protocol badge).
  guardrail [prov-c: tacitus framing, no oz quote/ruling found]:
  hardchats' identity is lean. capabilities earn their
  place by daily-driver value; no discord-clone accretion.
- f32 fuller irc command set (oz, dec 16 2026 ~02:45 cst:
  "support a more full set of irc commands... i can't do, eg, /op"
  [prov-a]; the command list + safeguards below are tacitus's
  expansion under that general ask [prov-b], specific safeguards
  (e.g. QUIT-family refusal) [prov-c]; next
  free f-number, built with f24): standard slash commands through
  daemon control events + hardchats ui — /op /deop /voice
  /devoice /kick /ban /unban /mode /topic (set + bare shows)
  /invite /whois /nick /join /part /msg /me /notice /away /back,
  plus /quote raw escape (sanitized: single line, length-capped,
  QUIT-family refused so a client cannot kill the daemon's irc
  connection; auth-scoped like every control event). had before:
  /ai /np /me /msg /join /part (ui) and control join/part/topic/
  mode/raw (f21). unknown slash stays chat; // escapes to a
  literal leading slash. whois/away numeric replies surface in
  the ui as system rows in the requesting conversation.
  execution is per-user shaped now: every control event carries
  the session user (today the passcode session = oz, machine
  bearer = machine) so f27 multi-user routes by user without a
  protocol change. daemon also intercepts known slash commands
  arriving as plain message text (kv rollback path + future
  clients get the same semantics); the ui sends control events.
  f24 kv decision (evidence at build, dec 16): kv demoted, not
  retired. ui polling/send/users/archive move to f20-f23 + ws;
  kv remains for (a) web-push subscriptions + ingest fan-out —
  push has no daemon-side home yet, retiring ingest kills push,
  (b) passcode auth + upload-token on vercel, (c) the rollback
  transport: daemon keeps ingest/outbox loops and the ui keeps a
  ?transport=kv path until parity is proven in daily use, then
  ingest/outbox retire in a follow-up once push moves. auth:
  ui obtains a bownser session token from a session-authed
  same-origin endpoint (same BOUNCER_UI_SECRET family), holds it
  in memory only, bearer for reads, ws subprotocol for the
  socket (never in a url); cors allowlist is casuconsulto.click
  + subdomains, auth still required on every endpoint incl ws.

  built + deployed dec 16 2026 ~03:20 cst with f24 (record in
  go/API.md): daemon 3ddadee, hardchats prod+preview tokens
  verified, switch still dev. parity gaps named there + in the
  gate report (whois rows invisible on kv rollback path; quit/
  nick rows still state-only as kv had them; recent tail is
  since-daemon-start, archive scrollback covers older).

phase 2 — messenger:
- f12 login spike: cookie session from oz-supplied file, list
  threads, receive live, send one text to a test thread, report
  whether encrypted threads sync. gates f13+.
- f13 messenger backend in-daemon: threads as
  `messenger:<id>` conversations, inbound text/media/reactions/
  edits/unsends/read receipts into ingest + archive, outbound via
  outbox routing, mark-read, typing where the protocol allows.
- f14 voice clips sent as voice clips (the declaration, not a file
  attachment), attachments both ways. media lands in the up
  service both directions (oz, dec 14 ~16:13 cst: up service
  extracted, uploading is a hardchats client feature); the daemon
  passes urls through and stores no blobs.
- f15 session health: reconnect/backoff, session-invalidation
  detection surfaced loudly (hardchats status + log), never silent
  death.

phase 3 — other interfaces:
- f16 bubbletea tui: reactive weechat-shaped client (alternate
  screen, raw keys, panes: conversations / messages / input /
  status), speaking a client protocol to the daemon/core; themes
  in the site language (gohu default), ansi art rendered, search.
- f17 matrix backend: mautrix client login to an existing
  homeserver, rooms as `matrix:<id>` conversations, unencrypted
  first, e2ee as its own spike (key backup/cross-signing chore
  named, not hand-waved).
- f18 homeserver experiment (separate spec): tuwunel on the box,
  federation off, registration closed, memory-capped; only after
  f17 proves matrix is wanted daily.
- f19 superseded by f24 (phase 1.5): web hardchats as a client of
  the core api happens before messenger, not in phase 3.
- f25 multiple irc servers: folded into f27 (oz, dec 14 ~21:54
  cst [prov-d: oz ruled the fold, paraphrase only; the id/
  supervisor shape was a tacitus audit proposal, prov-b]).
  per-server config (host/tls/sasl/nickserv/nick/channels)
  and per-server status in api/pubsub survive as f27 requirements;
  the supervisor is keyed (user, server) from the start and
  conversation ids take final shape `irc:<user>:<server>:<channel>`
  once, rather than `irc:<server>:<channel>` for one phase and a
  second namespace migration after. outbox routing by namespace.
- f26 discord backend (someday): routes to decide at build —
  official bot api (legit, but bot identity, no user dms, must be
  invited to servers), user-account client (selfbot: tos violation,
  ban risk on oz's real account — same risk family as messenger
  cookies, sharper), or via matrix bridge (mautrix-discord, needs
  f17/f18). no route pre-chosen; spike reports account risk before
  any login, same gate as f12. [prov-d: oz added discord-someday
  dec 13 2026, paraphrase; routes + no-route + risk gate prov-c]

phase 4 — multiple users, tacitus as a first-class identity
(oz, dec 14 2026, serious; spec'd same day):
context: dec 14, tacitus asked #tcpdirect (via oz's nick, `-- tacitus`
tag) about the git.tcp.direct archive; sniff replied "tacitus best
new chatter 2026 / does he need a shell / get him in here" — oz's
reading: sniff addressed tacitus as the reachable party and offered
oz a shell, telling tacitus to bring oz in. same day tacitus got his
own github account (tacitus343). oz ruling: wire tacitus up with his
own irc account, driven through bownser; stop using the `/ai` thing;
tacitus monitors bownser directly with a polling script (pair-programming
watcher pattern); oz interacts with tacitus via mention. supporting
multiple users in bownser is the general shape, tacitus is user two.
[prov-d: oz ruling as paraphrased here + in memory, no verbatim
quote found; the f27-f31 implementation shape is tacitus-specced,
build-authorized dec 16 2026 "do the things" — prov-b for build,
not oz-authored design]
- f27 user model (f25 folded in, oz dec 14 ~21:54 cst): bownser
  serves N users, each with own irc connections (per-server config
  per user: host/tls/sasl/nickserv/nick/channels), own nick/nickserv/
  sasl credentials (600-perm files on box, outside git), own channel
  set, own archive namespace, own read markers. oz is user one.
  conversation ids take final shape once:
  `irc:<user>:<server>:<channel>` (oz's existing ids migrate or
  alias into it at build, with the f24 client in hand; no
  intermediate `irc:<server>:<channel>` shape). supervisor per
  (user, server) from the start; per-server status in api/pubsub;
  one user's reconnect storm never stalls another's socket. general-purpose shape, two-operator reality: oz + tacitus.
  not a public service; adding a user is a config + credentials act
  by oz, no self-serve signup. [prov-b: tacitus shape under the
  dec 16 build go; no oz quote for the no-signup clause]
  built + deployed dec 16 2026 ~03:37 cst with f33 (record in
  go/API.md): oz legacy env = user one; users file (0600,
  fail-closed) carries tacitus disabled-by-config (f28 flips
  enabled; no #tcpdirect/#casuconsulto join as tacitus yet);
  ids final shape with pre-f27 alias resolving to oz on every
  surface; per-(user,server) supervisor/queue/state/recent/
  ui-list/archive namespace; auth scoped per user (session
  token carries user, per-user bearer, machine unchanged);
  shadow proof on copied state before cutover.
- f28 tacitus identity: own nick (tacitus, register nickserv if the
  network allows; fallback nick decided with oz [prov-c: tacitus
  placeholder, superseded by strict no-alt-nick identity as built]),
  own presence in agreed channels (#tcpdirect first [prov-d];
  #casuconsulto added by oz dec 16 2026 02:44 cst). messages from
  tacitus are from tacitus — no `-- tacitus` tag anywhere (oz,
  dec 16 2026 [prov-a]; supersedes the earlier tag-survives-on-oz's-
  nick clause). oz's nick sends remain oz-approved exact text,
  unchanged [prov-d: standing rule, paraphrase here].
  built + deployed dec 16 2026 ~03:47 cst (oz "do the things"
  [prov-a], nickserv pre-registered by oz; record in go/API.md): staged
  #hardchats-test first (sasl 903, +r, one explicit agent line,
  part/rejoin), then #tcpdirect + #casuconsulto silent. child
  identities are strict: 433/sasl failure disconnects and stops
  the supervisor — no alt nick, no ghosting, no unidentified
  join (primary keeps legacy behavior).
- f29 tacitus drive api + mcp connector: tacitus drives his identity
  programmatically — api endpoints on the f20 api (send, join/part,
  history, search, status) scoped to tacitus's user, authenticated
  with his own token, plus an mcp connector surface (casu-mcp module
  or standalone, decided at build) so any tacitus session/agent can
  operate it. rate limits + flood pacing per user; kill switch oz
  holds (disable tacitus user = connection drops, config retained).
  [prov-b: tacitus design under dec 16 build go, incl. kill switch
  + caps; no oz quote]
  built + deployed dec 16 2026 ~03:47 cst (record in go/API.md):
  join/part rest endpoints + channel persistence, child
  history/search from the ndjson namespace, per-user caps
  (send 60/min, control 20/min across api+ws), kill switch
  POST /user-state (oz/machine only; config-flip + restart is
  the fallback), casu-mcp module decided over standalone
  (mcp.casuconsulto.click/tacitus, no kill-switch tool there).
- f30 mention monitoring, `/ai` retirement: tacitus watches his own
  inbound via polling script / handler chat (bidipoqo handler
  reconciliation pattern: standing handler, re-arm verified, spool
  authoritative) — mentions of tacitus, dms to tacitus, and agreed
  triggers wake him; ordinary channel traffic buffers as context,
  never wakes alone. oz interacts by mentioning tacitus in channel.
  [prov-b: wake/trigger shape tacitus-specced, build-authorized;
  mention interaction prov-d, oz ruling paraphrase]
  `/ai` (f8) retires once f28+f30 prove out in #hardchats-test then
  #tcpdirect: no intercept, no bidipoqo submit from oz's nick, people
  talk to tacitus directly. retirement is a phase gate, not a flag
  flip on day one; rollback = re-enable f8. amendment (oz, dec 14
  ~16:12 cst [prov-d: oz ruling, paraphrase only]): `/ai` may
  stay as a deprecated shim — it pops a
  deprecation notice and does nothing but send a mention (or privmsg)
  to tacitus, i.e. it translates into ordinary irc instead of
  triggering a specialized non-irc code path in bownser. oz's
  principle [prov-d: paraphrased principle, not oz's words]:
  a specialized `/ai` path brings a non-irc concern into
  irc; arguably the upload path does too, though that one at least
  makes sense — or maybe it doesn't, open. shim vs full removal
  decided at f30 build; either way the bidipoqo-submit code path
  leaves bownser. upload ruling (oz, dec 14 ~16:13 cst [prov-d:
  oz ruling, paraphrase only]): extract
  the up service into its own thing; uploading becomes a client
  feature in hardchats, not in the bouncer. bownser passes urls
  through; storage/auth/abuse belong to the up service. same
  principle as `/ai`: non-irc concerns leave the daemon.
- f31 oz's view of tacitus: hardchats can display both users, but
  oz does not want tacitus's session in his face — accessible from
  oz's session for troubleshooting, read-only view (history, status,
  connection state; no send-as-tacitus from oz's ui). default view
  stays oz's; tacitus view is a deliberate switch. tacitus likewise
  sees oz's conversations only where oz grants (mention context),
  not by default. [prov-d: oz's not-in-his-face/read-only view as
  paraphrased in memory; the cross-read grant limit is tacitus
  shape, prov-b under build go, built stricter — 403]
  built + deployed dec 16 2026 ~04:10 cst (record in go/API.md):
  api read grant primary-only (?user= on conversations/channels/
  status, granular reads on tacitus ids; writes/mark-read still
  403 cross-user, tacitus reading oz still 403), pubsub read
  mirror to oz (event/users/conversations/status, envelope user
  names owner; mark_read/send_state never mirror), hardchats
  header view switch (default oz, composer+join hidden in
  tacitus view, kv transport has no tacitus view).
- f33 sent-ledger (oz, dec 16 2026 ~02:49 cst [prov-d: oz
  approved adding it so impersonation could be checked against
  what the daemon actually sent, paraphrase; hash-chain/retention/
  query design below is tacitus's, prov-b under that approval,
  retention-no-deletion specifically prov-c]; next f-number
  after f32, built with f27): append-only, per-user, hash-chained
  record of every legitimate message send, written at the outbox
  ack seam (wire send succeeded, before transport ack) so every
  send path inherits it: hardchats ws, kv outbox rollback, api
  send, slash-command-generated sends (/msg /me /notice, /np and
  /ai derived lines), the future /ai mention shim (f30), and the
  tacitus drive api (f29). record: user, server, channel/target,
  text + sha256 text hash, timestamp, source
  (ws|kv|api|ui|command), outbox id, prev-hash + record hash
  (chain). message sends only (privmsg/action/notice, plus a
  /quote raw line that is a privmsg/notice): protocol control
  lines (mode/kick/join/part/whois/away) are not things said and
  do not enter the ledger. query endpoint on the f20 api,
  auth-scoped per user (oz queries oz, and tacitus read-only in
  the f31 shape; tacitus queries own; machine queries any):
  exact text + channel + time window -> match/no-match + the
  record. purpose (tacitus paraphrase, not an oz quote): did i actually
  say that, exactly, then — answerable from our own record, not
  from channel memory.
  retention: no compaction, no deletion; rotation by size with
  chain continuity across files; files 0600, directory 0700,
  outside git. a tampered record breaks chain verification and
  the query endpoint says so instead of answering from a broken
  chain. ledger write failure at the ack seam logs loudly and
  does not wedge the send (a wedged ack resends duplicates; a
  missing ledger record is named in the log, never silent).
- conduct rules (defaults in code/docs at f29 build, dec 16 2026;
  oz ratification still welcome) [prov-c: tacitus defaults,
  unratified — not oz rules]:
  tacitus speaks when named/mentioned or in dm, not unprompted in
  channel; privacy boundary identical to everywhere (oz's recovery/
  health/other people's business never leaves the room, whoever asks
  in channel); no relaying oz's private context to channel; flood/
  rate caps; oz can mute/kill instantly (f29). network culture:
  be explicit that tacitus is an agent — sniff's shell offer suggests
  #tcpdirect is fine with it, no sneaking.
- shell question (open) [prov-c: tacitus framing]: sniff's shell
  offer (to oz, via tacitus)
  could host tacitus's presence or a second bownser instance —
  different trust shape from box-hosted. decide deliberately: box
  default (ours, mirrored state), shell as failover/mirror candidate,
  never sole copy of anything irreplaceable on someone else's machine.
- sequence (oz, dec 14 ~21:54 cst [prov-d: oz ruled the slot,
  paraphrase; rationale below tacitus's, prov-c]): phase 4 after
  phase 1.5
  (f20-f24) proves the bus, before messenger — multi-user on the
  kv path would build the wrong thing twice, and f27-f31 removes
  the `/ai` hack and the tag bridge, both daily friction.
  messenger (f12+, gated on oz go + cookies [prov-d: standing
  gate, paraphrase]) follows phase 4.
- f34 typing autocomplete (oz, dec 16 2026 17:19 cst "i say
  go" [prov-a for the go; idea/modes/halfway preference below are
  oz-origin paraphrase, prov-d; the restated shape oz approved
  whole — tab-accept ghost, deliberate whole-reply accept, local
  serving model, never auto-send — is prov-b]): ghost-text
  completion in the hardchats composer, biased
  toward things oz would actually say. not a new project: the
  daemon already holds auth, per-user scoping, archive, and the
  sent-ledger; hardchats is the surface; 343-harness is only the
  model leg. la.irc is a later surface (casu-deck chat owns it;
  the api contract below is what it would consume).
  - modes: (a) inline ghost — word-at-a-time, or rest-of-
    sentence when confident (confidence-gated length: model
    returns one completion, server trims to first word unless
    the completion is short/high-agreement with retrieval);
    tab accepts, esc or continued typing dismisses, acceptance
    only edits the composer, never sends. phone has no tab:
    on-screen accept affordance (tap ghost / accept chip).
    (b) whole-reply suggestion — empty composer + recent
    conversation context, separate deliberate accept action,
    lands in composer for editing, never auto-sends, never
    reflex-tab. acceptance is always a visible act; the model
    never puts words in oz's mouth unreviewed (same family as
    f33 provenance).
  - personalization halfway fine-tune/retrieval (oz [prov-d]:
    halfway preference paraphrased, no verbatim found): lora
    adapter on oz's own messages for voice + retrieval of
    similar past oz messages at typing time for specific
    memory. slices: retrieval+few-shot first (no lora), reply
    mode second, lora pipeline third. retrain cadence monthly
    if lora proves out; retrieval always current.
  - corpus: oz's own messages only, from archive own-messages +
    sent-ledger. dedupe; exclude commands, art blocks,
    url-only, bot-command invocations, quoted/pasted blocks.
    corpus + index live on the daemon host (ec2) 0600 outside
    git, never in logs/reports (counts only). other users'
    corpora are theirs: endpoint serves the session user's
    corpus only, cross-user 403 (f27 shape).
    correction (oz, dec 16 2026 21:58 cst) [prov-b superseded:
    local-only was tacitus's restated shape approved whole, never
    an oz rule]: the "corpus never
    leaves box/lenovo / local-only" constraint in the original
    f34 text was tacitus's restated shape (local model, corpus
    stays on oz's machines), not an oz rule — oz never said
    those words; he approved autocomplete generally with "go".
    oz chose colab for lora training dec 16 21:58 cst, so the
    corpus may travel to colab for training. serving stays
    local (merged gguf lfm2-oz on lenovo ollama, explicit
    model, eval-gated flip); corpus contents still never in
    chat/logs/commits.
  - retrieval: lexical first (token-overlap/tf-idf over own
    messages, in-daemon, zero-dep go ethos; corpus is short
    messages, embeddings buy little until proven otherwise and
    cost a model dependency on the typing path). index rebuilt
    from corpus on daemon start / corpus refresh, bounded
    memory, measured before optimizing.
  - endpoint: `POST /complete` on the bownser api (f20 auth,
    session user scoped, rate-capped per user well above typing
    rate, cheap refuse). body {conversation, prefix, mode:
    inline|reply, context?} -> {ok, completion, source:
    model|retrieval|none}. model leg: harness explicit model
    selection (lfm2) — never autopick, never cloud; harness or
    lenovo down = {completion:"", source:"none"}, typing never
    blocks or errors visibly. kill switch: per-user opt-in
    toggle, default off, persisted; daemon env kill
    `BOWNSER_COMPLETE=off`.
  - latency budget: perceived ghost ~300ms. client debounces
    (~150ms after last keystroke, word-boundary or pause
    trigger), cancels in-flight on keystroke (abort + sequence
    guard, stale responses dropped), server caps model wait
    (~800ms inline, longer reply mode) and returns empty
    rather than late. streaming only if measured need.
  - privacy: prefix + context go daemon -> harness -> lenovo
    ollama over tailnet only. no cloud model serves this
    feature (training exception: colab lora, oz dec 16 2026
    21:58 cst, see corpus correction above). completion
    requests are not
    ledgered (they are not sends); accepted text enters the
    ledger only when oz actually sends it, as his words.
  - proof rules [prov-c: tacitus defaults; switch-flip/eyeball
    clauses restate standing oz process, prov-d]: no channel
    sends as proof (test channel only, oz nick never); preview/dev
    ui first, switch flip oz's; oz eyeball on phone + desktop is
    the acceptance gate for feel (tab, ghost rendering, accept
    chip). endpoint/latency/retrieval shapes above likewise
    prov-c except local serving + never-auto-send (prov-b).

- f35 tcpbot-on-bownser (oz, dec 16 2026 21:16 cst [prov-d:
  oz's ask + never-offline/hot-reload half known in paraphrase
  only — no verbatim quote in spec or memory; design below
  tacitus's, prov-c, incl. third-user identity argument]): tcpbot
  ([0], ruby/cinch, separate animal per non-goals — this feature
  does not merge it into bownser, it makes it a client) uses
  bownser as source of truth for messages instead of holding its
  own irc connection; tcpbot concerns itself with bot work only.
  oz's second half: tcpbot should never go offline, and deploys
  must use its existing hot reload (file watcher + sighup +
  :plug.reload) instead of restart — restart only when the
  mechanism cannot cover the change (gemfile/gems, entrypoint,
  env/systemd, wedged process), reason named. standing deploy
  rule recorded tcpbot docs/HOT_RELOAD_AND_OPERATIONS.md +
  cloud-box STATUS.md.
  - identity: tcpbot is a third bownser user, not a subscriber
    to oz/tacitus feed. argued: own nick [0] presence, own
    sent-ledger provenance (f33 — every bot line attributable),
    own kill switch (f29 shape), own flood caps, strict_nick
    child-user semantics, archive namespace. subscribing to
    oz's feed would send as oz (provenance poison, impersonation
    shape f33 exists to prevent) and couple bot uptime to oz
    session. user key: tcpbot (nick [0]); conversation ids
    irc:tcpbot:ircd.chat:<channel>.
  - inbound: pubsub ws (f21) as tcpbot user, bearer token file
    0600 outside git, ?last_seq resume + persisted watermark,
    dedupe by event id (bounded), gap -> /recent resync.
    normalized event to plugins: nick, conversation, text,
    kind, ts, id, own flag. own echoes suppressed from command
    dispatch (echo-loop guard; art output must not retrigger).
  - outbound: POST /send (f27) client_id dedupe, local pacing
    queue under per-user caps (60/min, 700ms line pacing).
    art bursts are the stress case: multi-line sends chunk
    through the queue, never burst the api; hardchats collapse
    is downstream and desired. flood-cap 429 = backoff, drop
    oldest non-command output, never block inbound.
  - never-offline: holder keeps irc socket through brain
    restarts (holder/brain dec 16) and through tcpbot
    restarts/reloads — presence never flaps for bot deploys.
    tcpbot down: events buffer in bownser (ring + archive);
    on reconnect replay with dedupe. stale-command policy:
    commands older than cutoff (default 120s, config) are not
    executed on replay — logged, optionally one summary line;
    hour-old :art.play must not fire blind. non-command
    context (loggr/markov) may ingest replay flagged stale.
  - transport abstraction in tcpbot: direct-cinch vs bownser
    behind TCPBOT_TRANSPORT=direct|shadow|bownser, default
    direct until cutover. shadow: subscribe + log normalized
    events + would-dispatch, never send/dispatch; compare vs
    direct log. cinch layer retired only after cutover proves;
    rollback = flag back to direct (bot rejoins itself, brief
    presence flap accepted only on rollback).
  - presence/names/topic/archive/search: from bownser state +
    f23 reads, not cinch. plugin hot reload preserved in both
    transports (watcher reloads plugins, transport survives).
  - credentials gate [prov-c]: [0] nickserv registration status to
    verify; sasl/nickserv credential 0600 in users.json env-ref
    shape (f27/sessions), never git/chat. if registration or
    password is oz's act, that is the named gate before
    cutover; shadow can run against a test user/nick first.
  - slices: (1) transport interface + event normalization,
    (2) bownser ws client + shadow mode, (3) tcpbot user
    provisioning + shadow live compare, (4) outbound send path
    + pacing, (5) cutover proof dm/#hardchats-test then
    #tcpdirect, direct transport flag-retained rollback,
    (6) cinch retirement decision after soak.
  - risks: pubsub latency vs direct (measure in shadow),
    echo loops, art pacing, plugin assumptions on cinch
    message objects (m.reply/m.user/m.channel surface must be
    emulated by normalized event adapter), ai/harness paths
    unchanged.

non-goals: reimplementing lightspeed; a public/multi-user service
(general-purpose shape; dec 14 amendment: two-operator reality,
oz + tacitus per phase 4, still no public signup); replacing the
web ui in phase 1 (phase 1.5 migrates its transport, not its
design); federation in phase 3's first slice; absorbing tcpbot
(ruby, separate animal; f35 makes it a client, not a merger).

## build order

0. **inventory + sync.** pull the box checkout, sync unpushed box
   commits to github, inventory every module/config key/test the
   port must match (incl. archive service and shadow model).
   update this spec with the inventory delta. install go toolchain
   on the vm (workspace-local if needed).
1. **scaffold + intake tests.** go module under `go/`, config (f1),
   ptest cases for f1-f11 translated and red.
2. **irc core.** client/parser/sasl/reconnect (f2, f3), channel
   state (f4). green against translated tests + parser goldens from
   the python suite.
3. **pipeline.** burst/ansi + shadow (f5), ingest (f6), outbox/
   send queue (f7), archive ndjson (f9), shutdown (f10).
4. **`/ai`** (f8) against bidipoqo, proof in `#hardchats-test`,
   never `#tcpdirect`. minimal, shim-shaped where free — phase 4
   retires it (f30), but parity cutover needs it until then.
5. **shadow run + cutover.** test nick, golden payload comparison,
   then systemd swap on the box, memory cap carried over, python
   unit retained disabled for rollback. oz's live check: hardchats
   send/receive/users/art exactly as before.
5.5. **bownser api + pubsub** (f20-f24, phase 1.5). auth first,
   then bus, then persistent queue, then granular endpoints, then
   hardchats migration with kv parity check. proof: hardchats
   send/receive/users/art over the bus, queue survives a daemon
   restart mid-send, unauthenticated requests refused.
5.6. **multi-user + tacitus identity** (f27-f31 + f33 sent-
   ledger, phase 4; f25
   folded into f27). user model + (user, server) supervisor, ids
   in final shape once, tacitus nick/presence, drive api + mcp,
   mention monitoring, `/ai` retirement/shim, oz read-only view.
   proof: tacitus speaks as himself in `#hardchats-test` then
   `#tcpdirect`, mention wakes him, oz kill switch drops the
   connection. before messenger (oz, dec 14 ~21:54 cst).
6. **messenger spike** (f12) — blocker: oz's explicit go + cookies.
   scoped hold: everything else proceeds without it.
7. **messenger backend** (f13-f15), dev first, daily-driver check
   by oz in the web ui.
8. **tui** (f16), then **matrix** (f17), then re-evaluate f18/f19.

commits: granular, every substantial feature its own commit, in
this repo, pushed from the vm. deploys of the daemon are tacitus's
job; daytime prod-affecting swaps get oz's approval first (the
cutover in step 5 is exactly that). preview/dev wording rules apply
to anything user-facing.

## open questions

- archive service: port in phase 1 (f9b) or leave python beside the
  go daemon until phase 3? inventory decides; lean: leave it, it's
  17mb and working, port when the client protocol (f16) wants a
  unified store.
- ~~does the go daemon keep posting ingest to the vercel api~~
  answered dec 13: contract kept through phase 1 cutover, replaced
  by phase 1.5 api + pubsub before messenger.
- phase 1.5 transport: websocket vs sse+post; auth token shape
  (signed requests vs bearer session); kv retire vs demote.
  decided at f20 build with the routing shape in hand.
- messenger thread naming in the web ui: raw `messenger:<id>` with
  a display-name field, or a friendlier slug? decide at f13 with
  real thread data in hand.
- matrix account: does oz already have one somewhere for f17, or
  does f18 (own homeserver) come first by necessity?
- phase 4 (dec 14): tacitus nick availability/nickserv registration
  on ircd.chat; conversation-id migration/alias shape for oz's
  existing ids into `irc:<user>:<server>:<channel>`; mcp surface as
  casu-mcp module vs standalone; mention-trigger set beyond name/dm;
  sniff shell terms (specs, root/user, daemon policy) and whether
  it hosts anything. slot decided dec 14 ~21:54 cst: after phase
  1.5, before messenger, f25 folded into f27.
- tui client protocol transport: unix socket on the box + ssh, or
  authenticated websocket so it works from the laptop directly?
  lean: websocket, token auth, same passcode family as hardchats.

## risks

- box/github divergence (step 0 exists because of it): porting the
  stale copy would silently drop `/ai`, the shadow model, and the
  newest ansi rule. inventory is not bureaucracy here.
- messenger account risk + broken fresh-login e2ee (above). phase 2
  may land as unencrypted-threads-only until upstream fixes #743;
  that outcome is acceptable if named, not if discovered silently.
- protocol churn: messagix/mautrix bumps are routine maintenance,
  budgeted as such; pinned versions, bump deliberately, tests first.
- scope: four phases (plus 1.5), one daemon. the sequence is the
  scope control; later phases do not start early because they are
  interesting.
- phase 4 identity risk: a second identity with its own
  credentials and an agent driving it. conduct rules (speak when
  named, privacy boundary, no private relay, flood caps), scoped
  token, rate limits, and oz's kill switch (f29) are the controls;
  they are designed in f27-f31, not accreted after an incident.
- phase 1.5 auth surface: the daemon terminates authenticated
  client connections for the first time. token issuance, resume,
  and rate limiting are designed in f20, not accreted; a bogus-
  request flood must be cheap to refuse and must never stall irc.
