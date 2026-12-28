# bownser status

updated dec 27 2026 ~18:40 cst (quit/nick fanout 5755d79 deployed,
oz approved prod flip + brain restart: brain
293eca4+session-d950d65+quitfanout-5755d79 built from live base +
session + 5755d79 cherry-picks so undeployed main commits did not
ride along; brain-restart only, holder pid 1519100 unchanged, both
irc sessions reattached, rollback
bownser.bak-293eca4session-pre-quitfanout. no ui change needed,
canonical hardchats already synthesizes quit display text; prod
hardchats 200. main pushed via tacitus343 ssh key).

previously dec 27 2026 ~17:50 cst (session 30d sliding ttl deployed:
relay via driver token hardchats-76hwy2btz3wpnnru6a2p437aji verified
live; brain 293eca4+session-d950d65 brain-restart only, holder pid
1519100 unchanged, rollback bownser.bak-293eca4-pre-session-ttl.
main d950d65 / hardchats 99c33f9 pushed; brain built from live
293eca4 + session cherry-pick so undeployed watcher/passkey-rp
commits on main did not ride along).

- live: go daemon 293eca4 on ec2 (passkey cross-device shape,
  oz dec 20 rule one credential everywhere: new enrollments rp
  casuconsulto.click apex + residentKey required + transports
  [internal, hybrid] end-to-end; the one enrolled credential is
  legacy hardchats-rp, so login options stay on that rp with
  transports + count 1/legacy 1 until one synced apex enrollment
  from the phone flips them automatically — verified live;
  status/enroll unauth 401; brain restart only, holder pid
  1322877 unchanged, rollback
  bownser.bak-fdce0f6-pre-passkey-shape; detail go/API.md
  passkey section). previously fdce0f6 on ec2 (outbox long-poll push,
  dec 18 sweep item 8: GET /outbox?wait=25 held by relay sqlite
  store, cadence fallback for short-answering hosts; brain
  restart only, holder pid 1272836 unchanged, rollback
  bownser.bak-cff5df4-pre-outbox-longpoll; relay store migration
  + rollback in hardchats repo/README). previously cff5df4
  (passkey status endpoint; dec 18
  one-rp audit — hardchats kv verifier retired, client repointed
  here, brain restart only, holder pid 1272836 unchanged, rollback
  bownser.bak-56bfd25-pre-status). previously 56bfd25 (passkey login alternative,
  rp hardchats.casuconsulto.click, registry passkeys.json beside
  users.json, nobody enrolled yet — oz enrollment owed; detail
  go/API.md passkey section). previously dc1e16f (brain restarts only,
  holder pid 1198027 since dec 16 ~17:27 cst; state store
  GET/PUT /state/layout + ws fan-out, both users rev0 —
  first write is a client's; detail go/API.md). previously
  eab4187 predicate search, aa14a3f f34 slice 2.
- earlier: go daemon 3a8e832 on ec2 since dec 16 ~13:42 cst
  (`bouncer-go`, user ubuntu, loopback 127.0.0.1:8031 behind
  api-host caddy; cloudzy daemon inactive), casu-mcp bouncer_*
  on api.casuconsulto.click/bownser (dedicated mcp token acts
  as oz, no -- tacitus tag), daemon kv loops against ec2
  hardchats-relay local kv (not vercel), cloudzy prune timer
  disabled. hardchats ui still vercel canonical (flip oz's).
  detail: go/API.md vercel-exit + casu-deck contract sections.
- previously: go daemon 0305631 on cloudzy (`bouncer-go`, user oz,
  cap 48/80mb, rss ~14.1mib ps / ~7.2mb cgroup both users
  connected, NRestarts=0), oz + tacitus both connected
  ircd.chat (sasl + nickserv +r each), hardchats ui on ws
  transport (kv demoted, `?transport=kv` rollback), api
  https://api.casuconsulto.click/bownser/* auth on every
  endpoint incl ws.
- f28 tacitus identity deployed: own nick tacitus, present
  #hardchats-test + #tcpdirect + #casuconsulto (silent in the
  latter two; proof lines only in #hardchats-test). strict
  child identity: 433/sasl failure = disconnect + supervisor
  stops, no alt nick/ghosting/unidentified join.
- f29 drive api + mcp + kill switch deployed: POST /join
  /part (channel set persists to users.json), child
  history/search from ndjson namespace, per-user caps
  (send 60/min, control 20/min), POST /user-state kill switch
  oz/machine only (proven disable->drop, enable->rejoin all
  three; final enabled). casu-mcp module
  mcp.casuconsulto.click/tacitus (7 tacitus_* tools, no
  kill-switch tool), helper bin/tacitus.py in
  custom.casu-mcp connector. conduct defaults in SPEC f29 +
  tool descriptions.
- f27 multi-user + f33 sent-ledger live (ids
  `irc:<user>:<server>:<channel>`, alias resolves to oz;
  ledger logs/sent-ledger/<user>.ndjson, tacitus seq 2).
- hardchats: preview token hardchats-a6lworonly7eiarpsipnihpzqy,
  prod token hardchats-feuqviy2etl53i2v6mwyeg5zfi, switch dev
  (canonical serves preview ui + prod api; flip is oz's).
- rollback: box bownser.bak-86ca127-pre-f28f29 +
  users.json.bak-pre-f28f29 (older chain retained). python
  bouncer.service disabled/retained — keep until f28 + a week
  of f27 daily use, then drop (recommendation dec 16; f28 now
  proven, clock running).
- next gates: f30 mention monitoring + `/ai` retirement
  (prove in #hardchats-test then #tcpdirect), f31 oz's
  read-only tacitus view.
- oz eyeball owed: tacitus presence in #tcpdirect/
  #casuconsulto user lists; hardchats logged-in render,
  #tcpdirect send/receive, unread badges, kv rollback.
- detail: go/SPEC.md (f28/f29), go/API.md (deploy records).
