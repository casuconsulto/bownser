// GET /api/bouncer/messages — ui -> kv. session cookie (or bearer session).
//   ?channel=#chan&after=<id_or_ts>&limit=100
// no channel: returns just the channel list + daemon status, which is how the
// ui bootstraps (and how it checks the session without a login round-trip).
// after: a unix-ms timestamp returns messages newer than it; an id returns
// messages after that id in list order. limit defaults to 100, max 200.
//
// ?users=1 is the user-list branch, reached through the /api/bouncer/users
// rewrite (see vercel.json) to the router: the log is history, the user
// list is current state, and it lives at its own url — but the whole
// bouncer api is one serverless function now (router.js, dec 9, 2026),
// so /users rewrites here instead of being its own file. the branch reads
// the daemon's last
// membership snapshot (bouncer:users:<chan>) and returns it whole —
// { ok, channel, users: [{ nick, modes, prefix }], count, updatedAt,
// ageMs } — an unknown channel returns an empty list. the ui replaces
// its whole list from each response, so it always shows the state as
// it stands, or an empty list when nothing has been reported yet.

const lib = require('./_lib');

module.exports = async (req, res) => {
  if (req.method !== 'GET') {
    res.setHeader('Allow', 'GET');
    return lib.sendError(res, 405, 'method not allowed');
  }
  if (!lib.requireUi(req, res)) return;
  if (!lib.kvConfigured()) return lib.sendError(res, 503, 'kv not configured');

  const q = lib.queryOf(req);
  const limitRaw = parseInt(q.limit, 10);
  const limit = Number.isFinite(limitRaw) ? Math.min(Math.max(limitRaw, 1), 200) : 100;
  const channel = q.channel ? lib.normalizeConversation(q.channel) : null;
  if (q.channel && !channel) return lib.sendError(res, 400, 'invalid channel');

  if (q.users === '1' || q.users === 'true') {
    if (!channel) return lib.sendError(res, 400, 'channel is required');
    try {
      const raw = await lib.kv('GET', lib.usersKey(channel));
      let stored = null;
      try { stored = raw ? JSON.parse(raw) : null; } catch { stored = null; }
      const users = stored && Array.isArray(stored.users) ? stored.users : [];
      const updatedAt = stored && Number.isFinite(Number(stored.ts)) ? Number(stored.ts) : null;
      return lib.sendJson(res, 200, {
        ok: true,
        channel,
        users,
        count: users.length,
        updatedAt,
        ageMs: updatedAt ? Date.now() - updatedAt : null,
      });
    } catch (e) {
      return lib.sendError(res, e.status || 502, 'kv unavailable');
    }
  }

  try {
    let [channels, statusRaw] = await lib.kvPipeline([
      // the ui list, not the daemon's full set: only #tcpdirect plus
      // channels oz explicitly joined in the ui. empty set (first run)
      // falls back to just the default, it doesn't leak the daemon's
      // whole channel list into the ui.
      ['SMEMBERS', lib.UI_CHANNELS_KEY],
      ['GET', 'bouncer:status'],
    ]);
    // the fallback used to be a lie: an empty set rendered #tcpdirect
    // without storing it, so the first explicit join (#the, dec 9)
    // made the set {#the} and #tcpdirect vanished from the list until
    // it was rejoined. seed the default into the set when it's empty,
    // so the list on screen is always what's actually stored. (a set
    // that is empty because every channel was parted re-seeds the
    // default too — the same thing the old fallback rendered.)
    if (!channels || !channels.length) {
      try { await lib.kv('SADD', lib.UI_CHANNELS_KEY, lib.DEFAULT_CHANNEL); } catch { /* read stays honest */ }
      channels = [lib.DEFAULT_CHANNEL];
    }
    const status = lib.statusOf(statusRaw);
    const uiChannels = (channels || []).sort();
    const out = { ok: true, channels: uiChannels, status, messages: [] };
    if (!channel) return lib.sendJson(res, 200, out);

    const raw = await lib.kv('LRANGE', lib.channelKey(channel), -limit, -1);
    let messages = (raw || []).map((s) => { try { return JSON.parse(s); } catch { return null; } }).filter(Boolean);
    if (q.after !== undefined && q.after !== '') {
      const after = String(q.after);
      if (/^\d+$/.test(after)) {
        const ts = Number(after);
        messages = messages.filter((m) => m.ts > ts);
      } else {
        const idx = messages.findIndex((m) => m.id === after);
        if (idx >= 0) messages = messages.slice(idx + 1);
      }
    }
    out.channel = channel;
    out.messages = messages;
    return lib.sendJson(res, 200, out);
  } catch (e) {
    return lib.sendError(res, e.status || 502, 'kv unavailable');
  }
};
