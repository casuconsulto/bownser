# irc bouncer — subdirectory web ui + kv api

the web frontend of the `irc-bouncer` repo — it lives in `web/` here,
the daemon itself is the repo root (`main.py`, `bouncer/`). a web irc
client that lives under a subdirectory, not a subdomain:
`casuconsulto.click/hardchats`, with serverless api routes at
`/api/bouncer/*`, backed by vercel kv / upstash redis. the local daemon
holds the only irc connection; the browser never touches irc directly,
and no serverless function holds a tcp socket — everything crosses kv
over https.

```
browser --https--> /hardchats (static) + /api/bouncer/* (serverless)
daemon  --https--> POST /api/bouncer/ingest   (channel traffic -> kv)
daemon  --https--> GET  /api/bouncer/outbox   (your sends <- kv)
daemon  --https--> POST /api/bouncer/ack      (confirm sent)
```

## layout

```
web/
  hardchats/index.html   static ui (served at /hardchats) + boot snippet
  hardchats/app.js       login, channels, polling log, composer
  hardchats/appearance.js shared theme selector mount + legacy shim
  hardchats/style.css    direction 04 + theme reskins + selector aliases
  hardchats/themes.css   vendored central theme colors (ozmos343/themes,
                         adapters/hardchats.json; regenerate, don't edit)
  hardchats/fonts.css    generated @font-face + per-font stacks
  hardchats/fonts/       self-hosted woff2 (gohu + nerd fonts + symbols)
  hardchats/hub-bg.*     hub theme living background
  hardchats/tests/       jsdom suites (node tests/test-theme-selector.js)
  api/bouncer/_lib.js  kv rest client, auth, validation (not a route)
  api/bouncer/router.js  the single bouncer function: every /api/bouncer/*
                         url rewrites here with ?route=<name> (see below)
  api/bouncer/_*.js      one handler module per route, _-prefixed so
                         vercel does not make functions out of them:
                         _auth (POST auth, ui login), _ingest (POST ingest,
                         daemon bearer), _messages (GET messages + users),
                         _send (POST send), _outbox (GET outbox, daemon),
                         _ack (POST ack, daemon), _status (GET status),
                         _upload-token (GET upload-token, mints a token
                         for the up-service — see file uploads below),
                         _push-config / _push-subscribe / _push-unsubscribe
                         (web push; /push/test was removed dec 9, 2026)
  scripts/outbox-poller.mjs   daemon-side sketch: peek, send, ack
  scripts/merge-into-hub.sh   copy hardchats/ + api/ into projects-hub
  .env.example  vercel.json  package.json (zero dependencies)
```

## themes (unified selector)

hardchats adopted the shared casuconsulto.click theme selector
(dec 11, 2026; contract: `CONTRACT.md` in ozmos343/themes). the
settings panel mounts the hosted component
(`themes.casuconsulto.click/v1/selector.js`, progressive
enhancement — if it fails, the theme still applies and chat is
unaffected), offering phosphor/bbs/terminal/hub, the four themes
with structural css here. a cookie pick from another project falls
back to phosphor here, cookie preserved. the boot snippet inlined
in `index.html` paints the `casu-theme` cookie pre-paint; legacy
`hardchatsTheme`/`hardchatsFont`/`hardchatsPalette`/`hardchatsScheme`
picks paint via a small legacy script and are transcribed into the
cookie once by `appearance.js` (palette slugs map to central names:
p1-green→green, p3-amber→amber, p4-white→white, bbs-amber→amber,
bbs-green→green, bbs-ice→teal, bbs-magenta→magenta; a legacy font
differing from the theme's preferred transcribes as locked). theme
colors are vendored in `themes.css` from the central definitions —
regenerate from the themes repo, don't hand-edit (commands in the
file header). the shipped hub copy is synced back to the bownser
canonical copy (`web/hardchats/` + `web/api/bouncer/`) after deploy;
`web/scripts/check-hub-drift.py` in bownser compares the copies and
fails loudly on divergence.

## setup

1. **kv store.** in vercel: storage → create kv (upstash redis) and attach
   it to the project — that fills in `KV_REST_API_URL` /
   `KV_REST_API_TOKEN` automatically. or create a database at
   upstash.com and set `UPSTASH_REDIS_REST_URL` /
   `UPSTASH_REDIS_REST_TOKEN` instead. the code accepts either pair.
2. **secrets.** generate and set on the vercel project
   (settings → environment variables):
   ```sh
   openssl rand -hex 32                        # BOUNCER_API_TOKEN
   openssl rand -hex 32                        # BOUNCER_UI_SECRET
   printf '%s' 'your-passcode' | sha256sum     # BOUNCER_UI_PASSCODE_HASH
   ```
   | var | what it is |
   | --- | --- |
   | `KV_REST_API_URL` / `KV_REST_API_TOKEN` | kv rest endpoint + token |
   | `BOUNCER_API_TOKEN` | daemon bearer token |
   | `BOUNCER_UI_PASSCODE_HASH` | sha256 hex of the ui passcode (preferred) |
   | `BOUNCER_UI_PASSCODE` | plaintext passcode (fallback if no hash set) |
   | `BOUNCER_UI_SECRET` | hmac secret signing session cookies (falls back to the passcode hash) |
   | `UPLOAD_TOKEN_SECRET` | shared secret with the up-service, signs upload tokens (see file uploads) |
3. **deploy.** two shapes, same files:
   - *standalone test:* deploy this folder as its own vercel project
     (`vercel deploy --prod` from a temp copy, per the usual cli flow).
     the ui is then at `<project>.vercel.app/hardchats`.
   - *the real home:* `./scripts/merge-into-hub.sh`, then set the env vars
     on the **projects-hub** project and redeploy the hub with the
     extended deploy set — `index.html + assets/ + how-i-use-ai/ +
     infra/ + hardchats/ + api/ + cad-pems/ + vercel.json + .vercel/`
     (the manifest in the deploy-budget registry is the contract; a
     partial set silently 404s the missing dirs live). deploys go
     through the deployment driver, preview first — never a hand-rolled
     vercel cli copy.
     the ui is then at `casuconsulto.click/hardchats`, no dns change.
4. **daemon.** wire your local daemon to the three daemon endpoints
   (curl below), or start from `scripts/outbox-poller.mjs`, which
   peeks at the outbox and acks only what it actually sent
   (dry-run by default; `--live` once its `sendToIrc()` is wired).

## api

all `/api/bouncer/*` routes return `{ ok: true, ... }` or
`{ ok: false, error: "..." }`. unauthenticated requests get `401`.
validation failures get `400`. kv down gets `503` (not configured)
or `502` (unreachable). message text is capped at 500 visible chars
(irc formatting codes don't count against it; 2000 raw chars is the
backstop), channels must match `#[A-Za-z0-9_-…]{1,50}`, ingest takes at most 200 events per call, history is trimmed to the last 500 per channel.

### POST /api/bouncer/auth — ui login
```sh
curl -s -c cookies.txt -X POST https://casuconsulto.click/api/bouncer/auth \
  -H 'Content-Type: application/json' -d '{"passcode":"..."}'
# -> { "ok": true, "exp": 1796... } + HttpOnly, SameSite=Strict cookie
#    (Secure on https). DELETE /api/bouncer/auth logs out.
```

### POST /api/bouncer/ingest — daemon bearer
```sh
curl -s -X POST https://casuconsulto.click/api/bouncer/ingest \
  -H "Authorization: Bearer $BOUNCER_API_TOKEN" -H 'Content-Type: application/json' \
  -d '{"events":[{"channel":"#chan","nick":"someone","text":"hi","type":"message"}],
       "status":{"nick":"oz","server":"irc.example","ts":1796000000000}}'
# -> { "ok": true, "accepted": 1, "rejected": 0, "channels": ["#chan"] }
```
event `type`: `message | action | join | part | quit | nick | mode | kick | notice | system`.
system events (`join`/`part`/`quit`/`nick`/`mode`/`kick`) carry an empty
`text` from the daemon and the api synthesizes the display text
(`joined`, `left (reason)`, `is now known as <new>`, the mode string,
`kicked <victim>`), so they land in the log as muted system lines
instead of being dropped for having no body.
chat events (`message`/`action`/`notice`) may carry a `prefix` — the
role the author held when the daemon received the line (`~`/`&`/`@`/`%`/`+`,
stamped by the daemon from its membership state, frozen at receipt).
the api keeps a valid one and drops anything else; the ui renders it
before the nick, tier-coloured like the user list, so a message from an
op reads `@oz` the way a normal irc client shows it. system lines stay
plain: they describe the change itself.
`status.ts` is the heartbeat the ui's online pill reads: fresh within
60s = online, within 5min = stale, older = offline. every successful
`ingest` refreshes that timestamp even without a `status` object, so
the pill stays truthful while the daemon is posting traffic.

irc formatting survives ingest whole (dec 12, 2026: full color
everywhere): `\x02` bold, `\x03` color, `\x0f` reset, `\x11`
monospace, `\x16` reverse, `\x1d` italic, `\x1e` strike, `\x1f`
underline, plus leading spaces and tabs (alignment is content).
every other control byte is stripped. the ui renders the codes;
push notification bodies strip them, color digits included, so a
notification never reads `04,12hello`.

ansi art bursts collapse into one summary event. the daemon sends
the summary as the event `text` plus three optional fields:
`"is_art": true`, `"burst_count": <lines collapsed>`, and
`"art_lines": ["...", ...]` — the original block, codes, leading
spaces, and blank lines intact. the api validates and bounds them
(`is_art` a real boolean or derived from a usable block,
`burst_count` clamped to 10000, `art_lines` at most 100 lines /
600 raw chars a line / 32k total, non-string lines dropped); a bad
block is dropped, never a reason to reject the summary. the ui
renders the summary body as a link into the in-place viewer (see
ui behavior). the same fields ride archive rows and pass through
the archive proxy verbatim, so scrollback and search summaries
link the same way.

the daemon may also send `"users": { "#chan": [{ "nick": "...", "modes": "ov" }] }`
— its whole membership snapshot per channel, not a delta — whenever
membership changes, even with an empty `events` array. ingest stores
each snapshot wholesale at `bouncer:users:<channel>` (an empty list
clears a stale one), and reports the per-channel counts back.
modes are irc channel-user modes: `q` owner `~`, `a` admin `&`,
`o` op `@`, `h` halfop `%`, `v` voice `+`.

### GET /api/bouncer/messages — ui session
```sh
curl -s -b cookies.txt 'https://casuconsulto.click/api/bouncer/messages?channel=%23chan&limit=100'
# no channel: { ok, channels, status, messages: [] } (bootstrap + session check)
# with channel: + { channel, messages: [{ id, ts, type, channel, nick, text, direction, prefix }] }
# &after=<unix-ms> filters by time; &after=<id> returns messages after that id.
```

### GET /api/bouncer/users — ui session
```sh
curl -s -b cookies.txt 'https://casuconsulto.click/api/bouncer/users?channel=%23chan'
# -> { ok, channel, users: [{ nick, modes, prefix }], count, updatedAt, ageMs }
# the user list is a separate endpoint from the log on purpose: the log
# is history, this is current state. the ui replaces its whole list
# from each response, so it always shows the daemon's last snapshot.
# an unknown channel (or one with no snapshot yet) returns an empty list.
# plumbing note: the whole bouncer api is one serverless function
# (router.js). every /api/bouncer/* url is a vercel rewrite to
# /api/bouncer/router?route=<name> (see vercel.json) — /users goes to
# ?route=messages&users=1. the hub is on vercel's hobby plan, capped at
# 12 serverless functions, and the bouncer alone used to be 11 files;
# the rewrite keeps the public urls stable while the function count
# stays at 1. the handlers are _-prefixed modules in the same dir,
# which vercel does not count as functions (same convention as _lib.js).
```

### POST /api/bouncer/send — ui session
```sh
curl -s -b cookies.txt -X POST https://casuconsulto.click/api/bouncer/send \
  -H 'Content-Type: application/json' -d '{"channel":"#chan","text":"hello","kind":"message"}'
# -> { "ok": true, "id": "...", "ids": ["..."], "count": 1 }
# kind: message | action | join | part. "/me ..." text becomes an action.
# multiline text splits here, one outbox item per line (empty lines
# skipped, at most 20 lines, each line at most 500 visible chars) — "/me ..."
# applies to every line. the response carries one id per line.
```

### GET /api/bouncer/outbox + POST /api/bouncer/ack — daemon bearer
```sh
curl -s 'https://casuconsulto.click/api/bouncer/outbox?limit=20' \
  -H "Authorization: Bearer $BOUNCER_API_TOKEN"
# -> { "ok": true, "items": [{ id, ts, channel, text, kind }], "count": 1, "popped": false }
# default is a peek: items stay queued until acked, so a daemon crash
# between read and send loses nothing. ?pop=1 pops destructively instead.
curl -s -X POST https://casuconsulto.click/api/bouncer/ack \
  -H "Authorization: Bearer $BOUNCER_API_TOKEN" -H 'Content-Type: application/json' \
  -d '{"ids":["..."]}'
# -> { "ok": true, "acked": ["..."], "missing": [] }
```

### GET /api/bouncer/status — ui session
```sh
curl -s -b cookies.txt https://casuconsulto.click/api/bouncer/status
# -> { "ok": true, "channels": ["#chan"], "status": { nick, server, ts, ageMs, online, stale, state } }
```

### GET /api/bouncer/upload-token — ui session
```sh
curl -s -b cookies.txt https://casuconsulto.click/api/bouncer/upload-token
# -> { "ok": true, "token": "<payload_b64>.<sig_b64>",
#      "uploadUrl": "https://up.casuconsulto.click/upload", "expiresIn": 600 }
# 401 without a ui session; 503 when UPLOAD_TOKEN_SECRET is unset (never
# mints unsigned). the token is the up-service's contract: compact json
# {"exp": <unix seconds, now + 600>} base64url, no padding, hmac-sha256
# over the payload with the shared secret, base64url, no padding. the
# service verifies signature + expiry itself and answers 401 to a bad or
# expired token.
```

### GET /api/bouncer/archive — ui session
```sh
curl -s -b cookies.txt 'https://casuconsulto.click/api/bouncer/archive?mode=history&channel=%23tcpdirect&before_ts=1765500000&limit=100'
# -> { "ok": true, "messages": [{ "id", "ts", "channel", "nick", "text",
#      "type", "prefix", "echo", "is_art"?, "burst_count"?,
#      "art_lines"? }] ascending, "has_more": bool }
curl -s -b cookies.txt 'https://casuconsulto.click/api/bouncer/archive?mode=search&q=needle&limit=50'
# -> { "ok": true, "results": [same shape, newest first], "has_more": bool }
# search takes an optional &channel= (omit = every conversation) and an
# optional &before_ts= for paging older results.
```
the kv window only holds the last 500 messages per conversation; the
full history lives in the archive service on the box, and this route
is the only bridge to it — a proxy that holds the archive bearer
token server-side (`ARCHIVE_API_BASE` + `ARCHIVE_API_TOKEN` in the
vercel env) so it never reaches the browser. params are validated
and clamped here (limit ≤ 200 history / ≤ 100 search, q capped at
200 chars, channel must be a conversation — channel or dm nick);
`before_ts` is unix seconds (float), and a millisecond value is
scaled down rather than rejected. upstream gets an 8s timeout;
failures map to fixed `{ ok: false, error }` strings (502
unavailable, 504 timeout) with nothing of the upstream body echoed.
env unset -> 503 `archive not configured`, and the ui degrades to
"archive unavailable" with chat untouched. archive `ts` stays in
seconds end to end; the ui converts to ms for rendering.

### POST /api/bouncer/prune — daemon bearer only

kv stale-key prune policy (dec 11, 2026): kv is the hot window only
(500 messages per conversation); the box archive is the safety net
for old convo, so a conversation nobody has in the ui and that has
gone quiet can leave kv without losing history. a conversation is a
candidate iff it is **not** in `bouncer:ui-channels` (dms land there
too, so they're protected the same way; `#tcpdirect` is protected
unconditionally) **and** its newest stored message is older than
`max_age_days` (default 30), or its list is empty. unparseable
timestamps are kept, always.

```sh
curl -s -X POST https://casuconsulto.click/api/bouncer/prune \
  -H "Authorization: Bearer $BOUNCER_API_TOKEN" -H 'Content-Type: application/json' \
  -d '{"dry_run": true, "max_age_days": 30}'
# -> { "ok": true, "dry_run": true, "max_age_days": 30, "scanned": N,
#      "candidates": [{ "channel", "last_ts" (ms, null if empty), "count" }],
#      "deleted": [], "capped": false }
```

`dry_run` defaults to **true** — only an explicit `false` deletes.
a live run deletes `bouncer:msgs:<chan>` + `bouncer:users:<chan>` for
candidates only, oldest first, capped at 50 conversations per run
(`capped: true` when more are waiting; the next run takes the rest).
the box runs this weekly via `bouncer-prune.timer` in **dry-run
only** until oz flips it after reading the candidate logs — see the
bownser repo readme (`tools/prune_kv.py`). tests:
`node hardchats/tests/test-prune.js`.

## image + audio + video + text + json uploads

the ui never uploads to vercel: it mints a token, posts the file
straight to the up-service, then sends the result as one chat message.

```
browser --GET--> /api/bouncer/upload-token   (ui session, 10-min token)
browser --POST-> https://up.casuconsulto.click/upload
                 multipart {file, token, describe?}
                 (images 10mb, audio 50mb, video 100mb, text/json 5mb)
browser --POST-> /api/bouncer/send  "<url> — <description>"
                 (just the url when description is null — always,
                 for audio/video/text/json, which the service never
                 describes, and for images when the describe toggle
                 is off)
```

the up-service is a small fastapi app on the cloudzy box
(`up.service`, `127.0.0.1:8005`, caddy at `up.casuconsulto.click` on
443 — no port in the url since dec 9, 2026, when sshd was moved to
22-only and caddy took 443). repo `/srv/projects/up`, local-only git,
not pushed to github. it sniffs the content (images jpeg/png/webp/
gif/heic by magic bytes, audio mp3/wav/flac/ogg/m4a/opus/caf/aac/
aiff/amr/wma the same, video mp4/webm/mov/mkv — mp4 vs m4a decided by
the video track in the moov box, not the ftyp brand — text as utf-8,
json as valid json — never the filename), stores it at
`files/<16-hex-id>.<ext>` with a `<id>.meta.json` sidecar. audio is
transcoded to mp3 on the way in (ffmpeg, unless already mp3 or the
transcode fails — then the original is stored as-is), so every audio
link plays anywhere. images are described in one sentence via the
343 harness ONLY when the upload posts `describe=1` (opt-in, off by
default) — a describe failure never fails the upload, `description`
just comes back null. serving is one path per modality, no extension
in the url: `GET /img/<id>`, `/audio/<id>`, `/vid/<id>`, `/txt/<id>`
(json is text — it lives under `/txt/`, served as `application/json`;
the old `GET /<id>.<ext>` shape still works); `GET /<id>.json` the
sidecar, `GET /health` is `{"ok": true}`. the shared secret
`UPLOAD_TOKEN_SECRET` lives in `/srv/projects/up/up.env` on the box
(600, oz-owned) and as a secret env var on the vercel project — the
same value both sides, set once, never printed anywhere. video is
100mb not 200 — the box has 1gb of ram and the upload is read into
memory, so a 200mb cap oom-killed the test (dec 9).

the ui flow (hardchats/app.js): 📎 opens a hidden `<input
type="file" accept="image/*,audio/*,video/*,.txt,.json" multiple>`;
dropping a file on the log / composer works too (the whole chat panel
is the drop zone, so it works at phone width), and so does pasting
one — ctrl+v on desktop, paste from the clipboard on mobile, both
read `clipboardData` items. none of that sends anything: pick / drop /
paste only *stages* the file on the composer, with a small preview —
a thumbnail for images, a first-frame video preview for video, a
rough waveform above the filename chip for audio (a canvas drawn
from 48 peaks decoded in an offline audio context at stage time;
chip alone when the browser can't decode the format — amr, wma —
or the file is over the 10mb decode cap), a filename chip for text
files — and an × on each to drop it before sending. when an image is staged the preview strip also shows
a `describe images` checkbox (off by default, persisted in
localStorage) — the only place the describe opt-in lives, so the
composer stays clean. send (enter, or the send button) uploads
the staged files one at a time, in order, one message per file,
after any typed text. a clipboard with no file in it is a plain text
paste and is never intercepted. the status line shows `uploading…`
then `describing…` while an image runs with the toggle on (everything
else skips the describing step — there is no description — and sends
just the url); any failure shows a plain error there and the file
stays staged, so send can be hit again to retry it. the sent url
linkifies via the irc formatting parser, and the send api / daemon
are untouched — the file post is an ordinary `/send` message, one
line, optimistic pending row until the daemon echo arrives. switching
channel or logging out drops staged files. staging is default-allow:
a file the browser reports with no type (the ios files app does this
for audio) or with a type the ui doesn't recognise (a uti like
public.mpeg-4-audio instead of a mime type) is staged anyway, and
the up-service sniffs the content and 415s what it doesn't take,
with the error shown at send time — a silent drop is worse than a
visible server rejection. that was the dec 9 m4a failure: a clip with
no reported type never reached the server at all, no error, nothing
staged. the send button is disabled (no background, darkened) until
there is something to send — text in the box or a staged file — so
it can't be tapped on an empty composer.

tap to mention: every chat row is tappable — tap one and its author
lands in the composer as a mention (`nick: `, the irc address form).
one mention at a time, held in `mentionNick` state and rendered into
the box from that state; tapping another row replaces it, never
stacks, and a hand-typed leading `word: ` is replaced the same way.
the box stays editable: deleting the prefix by hand clears the state.
links still follow the link, and selecting text is never treated as a
tap. system lines, own rows, and your own nick are not mentionable.
a mention in front of a slash command is stripped for command
detection, so `/join` still works; plain messages keep the mention,
where it is the address. switching channel or logging out clears it.

## kv data model

| key | type | contents |
| --- | --- | --- |
| `bouncer:channels` | set | channel names seen or joined |
| `bouncer:msgs:<channel>` | list | json messages, `RPUSH` + `LTRIM -500`, `{ id, ts, type, channel, nick, text, direction }` |
| `bouncer:outbox` | list | json outbound items, `{ id, ts, channel, text, kind }` |
| `bouncer:users:<channel>` | string | json `{ channel, users: [{ nick, modes, prefix }], ts }` membership snapshot |
| `bouncer:status` | string | json `{ nick, server, ts }` heartbeat |

## ui behavior

- login gate: the log only renders after `/auth` succeeds; a 401
  mid-session drops back to the login form.
- channel sidebar (horizontal bar on mobile), daemon status pill
  (online / stale / offline + nick, server, seconds since heartbeat).
- message log: timestamp, nick, body; own messages amber with a
  `you` nick, joins/parts/quits/nicks/modes/kicks muted system lines.
  auto-scrolls only while you are already at the bottom. `/me`
  actions render as one line — `* @nick does the thing`, the whole
  line (timestamp included) pink italic — not a nick column plus a
  body that repeats the handle. (before dec 9 the row read
  `nick * nick text` — the handle twice.)
- user list (right column, collapsible on mobile): ops first, then
  halfops, voiced, plain, alphabetical inside each tier, with the
  `@` / `%` / `+` prefix; your own nick is highlighted. it polls
  `/users` on the same tick as the log and is replaced wholesale
  from each snapshot, with the snapshot's age shown underneath.
- composer: a textarea — enter sends, shift+enter adds a line.
  slash commands (single-line only): `/ai <question>` (ask tacitus,
  the answer lands in the channel), `/np` (now playing),
  `/me <action>`, `/msg <nick> <message>`, `/join #chan`,
  `/part [#chan]`. typing `/` as the first character opens a
  command picker above the composer — it filters by prefix while
  the command name is being typed, a tap (or enter/tab on the
  highlighted row, arrows to move) drops `/cmd ` into the box, and
  esc or a tap elsewhere dismisses it until the text changes. enter
  completes while the picker is open and only sends once a space
  (the argument phase) has closed it. the picker reads the raw box,
  so a tapped mention in front (`nick: /…`) never opens it. the
  registry is `SLASH_COMMANDS` in `app.js`, paired by comment with
  the send handler's branches (`/ai` and `/np` ride the generic
  slash fallthrough to the daemon).
  a multiline send goes out as one message per line, one optimistic
  pending row per line, until each line's daemon echo arrives.
- file upload: 📎 before the send button, drop a file on the
  log / composer (whole chat panel is the drop zone, phone-width
  included), or paste one (ctrl+v / mobile clipboard paste while
  the composer or chat panel is focused). images, audio, video,
  text and json accepted; token -> upload -> one
  `<url> — <description>` message for images with the describe
  toggle on, just the url otherwise (and always just the url for
  audio/video/text/json); `uploading…` / `describing…` (images with
  the toggle on only) in the status line,
  plain error there on failure, nothing sent. several pasted or
  dropped files go one at a time, one message per file. plain text
  paste into the composer is never intercepted. see file uploads
  above.
- links in messages are linkified in the ui (http(s):// and www.),
  opening in a new tab (`target="_blank"` + `rel="noopener"`).
  trailing punctuation and unbalanced closers stay outside the link.
- full irc color everywhere: one formatting parser renders every
  message body — live log, archive scrollback, search results and
  context — as spans and text nodes only (message content never
  reaches `innerHTML`, so a message can never inject markup).
  `\x03` fg[,bg] against the mirc 0-15 palette (css vars/classes
  in `style.css`, darkest slots lifted to read on the dark panes),
  bold/italic/underline/strike/reverse/monospace toggles, bare
  `\x03` and `\x0f` resets; urls linkify per formatted segment and
  keep their color. search matching runs on the visible text, so
  a query never matches or leaks color-code digits, and the match
  highlight is a real `<mark>` around the formatted piece.
- ansi art viewer: a summary row carrying `art_lines` renders its
  body as a link (44px tap target; tapping it never triggers the
  mention tap). the link opens an in-place overlay — just the
  block, black ground, exact lines including blanks, properly
  colored, in a `<pre>` whose font size fits the widest visible
  line (8px floor: very wide art scrolls sideways rather than
  shrinking to illegibility; tall art scrolls vertically). ×,
  backdrop tap, or esc closes; focus lands on the × and returns
  to the link. after a hub deploy, sync the exact shipped
  `hardchats/` + `api/bouncer/` back to bownser `web/` and run
  `web/scripts/check-hub-drift.py` there against this hub tree.
- archive scrollback + search: the bar above the log loads older
  history from the archive (scrolling near the top does too), one
  100-message page at a time, prepended with the scroll position
  preserved and deduped against the kv window by id and by
  (ts, nick, text) — the seam never double-renders. it ends at a
  quiet "beginning of archive" line; a failed page offers inline
  retry. ⌕ in the header opens search (this conversation / all
  conversations, more-results paging); results show channel, nick,
  date, and the match highlighted, and tapping one switches to that
  conversation if needed and loads the archive context around the
  message, flashed, with live poll appends held until "back to
  live" reloads the kv window. rows older than today carry a date
  (`dec 9 14:03:22`). when the archive isn't configured both
  surfaces say so and chat carries on.
- polling: ~1750ms while the tab is visible, 10s while hidden,
  plus an immediate poll when the tab comes back. the next tick is
  scheduled in a `finally`, so one rejected fetch can stale a single
  poll but never kills the loop — before dec 9, 2026 a lone network
  blip stopped all polling silently while the page kept looking alive,
  which is how a user list went stale for minutes with no error shown.

## deliberate choices

- **kv over rest, zero deps.** no `@upstash/redis` install, no tcp
  sockets in serverless — the functions are plain `fetch` calls,
  which is also why this deploys into the static hub project with
  nothing but an `api/` dir added.
- **outbox peek + ack, not pop.** at-least-once delivery for the
  daemon; a crash cannot eat a message. `?pop=1` exists for
  daemons that prefer at-most-once.
- **sends are not written to history.** the daemon's ingest of its
  own echo is the single source of truth for the log, so a message
  can never appear twice. the ui shows it as pending meanwhile.
- **sessions are hmac-signed, 30d sliding, `HttpOnly; SameSite=Strict`**
  (renewed at half-life on any authed request; only 30d idle expires).
  `Secure` is set on https and omitted on plain localhost so
  `vercel dev` still works. the passcode itself is never stored —
  only its sha256 is compared.
- **no-js note.** the client needs javascript (log, polling,
  composer are all client-side); the page says so in a `<noscript>`
  block rather than pretending otherwise.
