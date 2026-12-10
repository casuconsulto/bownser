// POST /api/bouncer/ingest — daemon -> kv. bearer BOUNCER_API_TOKEN.
// body: { "events": [ { channel, nick, text, type?, ts?, id?, direction? } ],
//         "users": { "#chan": [ { nick, modes } ] },
//         "status": { "nick": "...", "server": "...", "ts": 123 } }
// "users" is the daemon's whole membership snapshot per channel — the
// state as it stands, not a delta — sent whenever it changes, even with
// an empty events array (a join in a quiet channel still has to reach
// the ui). each snapshot overwrites bouncer:users:<chan> wholesale, so
// the ui's separate /users endpoint always reads current state, and a
// channel reported as [] clears a stale list instead of leaving it up.
// events are appended per channel (RPUSH + LTRIM to the history cap),
// channels are added to the bouncer:channels set, and status (when given)
// refreshes bouncer:status, which is what the ui uses for the online pill.
// no persistent socket: the daemon is a plain https client that posts here.
// push: accepted chat messages (inbound message/action/notice only — not
// join/part/quit/system, not the daemon's echo of your own sends) are
// fanned out to stored web-push subscriptions before the response, best
// effort: a push failure never fails the ingest, and the push counts ride
// along in the response so the daemon log shows they went out. "not your
// own sends" needs the nick check, not just direction: the echo comes
// back from the server as an inbound message from oz, so
// direction alone lets it through and oz gets notified about his own
// messages. (dec 7, 2026.)

const lib = require('./_lib');
const push = require('./_push');

module.exports = async (req, res) => {
  if (req.method !== 'POST') {
    res.setHeader('Allow', 'POST');
    return lib.sendError(res, 405, 'method not allowed');
  }
  if (!lib.requireDaemon(req, res)) return;
  if (!lib.kvConfigured()) return lib.sendError(res, 503, 'kv not configured');

  let body;
  try {
    body = await lib.readJson(req);
  } catch (e) {
    return lib.sendError(res, e.status || 400, 'invalid json');
  }
  if (!Array.isArray(body.events)) return lib.sendError(res, 400, 'events must be an array');
  if (body.events.length > lib.MAX_EVENTS_PER_INGEST) {
    return lib.sendError(res, 400, `at most ${lib.MAX_EVENTS_PER_INGEST} events per request`);
  }

  const byChannel = new Map();
  let rejected = 0;
  for (const ev of body.events) {
    const msg = lib.normalizeEvent(ev);
    if (!msg) { rejected += 1; continue; }
    if (!byChannel.has(msg.channel)) byChannel.set(msg.channel, []);
    byChannel.get(msg.channel).push(msg);
  }

  // membership snapshot, when the daemon sends one. a malformed users
  // body is a 400 — silently dropping it would leave the ui showing a
  // list the daemon no longer believes in, which is exactly the drift
  // this endpoint exists to prevent.
  let users = null;
  if (body.users !== undefined) {
    users = lib.normalizeUsers(body.users);
    if (users === null) return lib.sendError(res, 400, 'users must be an object of channel to user lists');
  }

  const commands = [];
  for (const [channel, msgs] of byChannel) {
    // a dm conversation is not a channel the daemon is in: it goes in
    // the ui list (so an inbound dm from someone new shows up as a
    // conversation to open), never in the daemon's channel set.
    if (lib.isDm(channel)) {
      commands.push(['SADD', lib.UI_CHANNELS_KEY, channel]);
    } else {
      commands.push(['SADD', 'bouncer:channels', channel]);
    }
    commands.push(['RPUSH', lib.channelKey(channel), ...msgs.map((m) => JSON.stringify(m))]);
    commands.push(['LTRIM', lib.channelKey(channel), -lib.MAX_HISTORY, -1]);
  }
  if (users) {
    const now = Date.now();
    for (const [channel, list] of Object.entries(users)) {
      commands.push(['SADD', 'bouncer:channels', channel]);
      commands.push(['SET', lib.usersKey(channel), JSON.stringify({ channel, users: list, ts: now })]);
    }
  }
  try {
    if (commands.length) await lib.kvPipeline(commands);
  } catch (e) {
    return lib.sendError(res, e.status || 502, 'kv unavailable');
  }

  // heartbeat: ANY successful ingest proves the daemon is alive, so the
  // status timestamp refreshes on every call — not only when the daemon
  // sends an explicit status object. nick/server are kept from the last
  // explicit status when the call doesn't carry new ones. (nov 29: the
  // daemon drained buffered events after an outage but sent no status,
  // so the pill stayed offline while traffic was flowing.)
  let ownNick = null;
  try {
    const storedRaw = await lib.kv('GET', 'bouncer:status');
    let stored = null;
    try { stored = storedRaw ? JSON.parse(storedRaw) : null; } catch { stored = null; }
    const provided = body.status && typeof body.status === 'object' ? body.status : null;
    const status = {
      nick: provided && typeof provided.nick === 'string' ? provided.nick.slice(0, 32)
        : (stored && stored.nick) || null,
      server: provided && typeof provided.server === 'string' ? provided.server.slice(0, 128)
        : (stored && stored.server) || null,
      ts: provided && provided.ts !== undefined ? lib.normalizeTs(provided.ts) : Date.now(),
    };
    ownNick = status.nick;
    await lib.kv('SET', 'bouncer:status', JSON.stringify(status));
  } catch (e) { /* heartbeat is best-effort; the ingest itself already landed */ }

  const accepted = [...byChannel.values()].reduce((n, msgs) => n + msgs.length, 0);
  // web push fan-out, best-effort and never fatal to the ingest.
  let pushResult = { sent: 0, gone: 0, errors: 0, subs: 0 };
  try {
    const pushable = [...byChannel.values()].flat().filter((m) =>
      (m.type === 'message' || m.type === 'action' || m.type === 'notice') &&
      m.direction === 'in'
    );
    pushResult = await push.fanOut(pushable, { ownNick });
  } catch {
    pushResult = { sent: 0, gone: 0, errors: 1, subs: 0 };
  }
  return lib.sendJson(res, 200, {
    ok: true, accepted, rejected, channels: [...byChannel.keys()],
    users: users ? Object.fromEntries(Object.entries(users).map(([c, l]) => [c, l.length])) : undefined,
    push: pushResult,
  });
};
