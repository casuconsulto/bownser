# bownser api (f20) — routing decision + deploy shape

status: server + auth built (f20), listener default off, prod
daemon untouched. public routing NOT yet made — it is a
prod-affecting infra change needing oz approval (below).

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

## exact changes needing oz approval (not made)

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
