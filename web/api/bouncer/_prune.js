// POST /api/bouncer/prune — daemon-only stale-key prune for kv.
//
// policy (dec 11, 2026, oz): kv is the hot window only (500 msgs per
// conversation, ltrimmed at ingest); the box archive (sqlite + ndjson)
// is the safety net for old convo, so a kv conversation that nobody
// has in the ui and that has gone quiet can be dropped from kv
// without losing history. a conversation is a prune candidate iff:
//
//   - it is NOT in bouncer:ui-channels (the ui list oz curates —
//     dms land there too, so a dm conversation is protected the same
//     way; #tcpdirect, the default, is protected unconditionally), AND
//   - its newest stored message is older than max_age_days
//     (default 30), or its list is empty.
//
// body: { "dry_run": true|false, "max_age_days": 30 }
// dry_run defaults to TRUE — only an explicit false deletes anything.
// the box timer posts dry_run:true until oz flips it after reading
// candidate logs. live runs delete bouncer:msgs:<chan> +
// bouncer:users:<chan> for candidates only, oldest first, capped at
// MAX_DELETIONS_PER_RUN conversations per run so one bad run is
// bounded; the next weekly run picks up the rest. bouncer:channels
// (the daemon's own set) is left alone — ingest re-adds on traffic,
// and the set is not what keeps history alive.
//
// auth: daemon bearer only (requireDaemon, same as ingest). the ui
// session and the mcp token do not get to delete history windows.
// response: { ok, dry_run, max_age_days, scanned, candidates:
// [{ channel, last_ts, count }], deleted: [channel...], capped }
// last_ts is ms (null for an empty list). no secrets anywhere.

const lib = require('./_lib');

const MSGS_PREFIX = 'bouncer:msgs:';
const USERS_PREFIX = 'bouncer:users:';
const DEFAULT_MAX_AGE_DAYS = 30;
const MAX_DELETIONS_PER_RUN = 50;
const SCAN_COUNT = 100;
const MAX_SCAN_ROUNDS = 100; // 100*100 keys is far past any real count

// stored ts is ms (normalizeTs at ingest), but scale a seconds-shaped
// value the same way normalizeTs does rather than reading 1970 and
// pruning a live channel. unparseable -> null -> never a candidate.
function lastTsOf(raw) {
  if (!raw) return null;
  try {
    const msg = JSON.parse(raw);
    const n = Number(msg && msg.ts);
    if (!Number.isFinite(n) || n <= 0) return null;
    return n < 1e11 ? n * 1000 : n;
  } catch {
    return null;
  }
}

async function scanMsgKeys() {
  const keys = [];
  let cursor = '0';
  for (let round = 0; round < MAX_SCAN_ROUNDS; round += 1) {
    // upstash rest supports SCAN with MATCH/COUNT like any redis.
    const res = await lib.kv('SCAN', cursor, 'MATCH', `${MSGS_PREFIX}*`, 'COUNT', SCAN_COUNT);
    if (!Array.isArray(res) || res.length !== 2) break;
    cursor = String(res[0]);
    if (Array.isArray(res[1])) keys.push(...res[1]);
    if (cursor === '0') break;
  }
  return [...new Set(keys)];
}

async function findCandidates({ maxAgeDays, now }) {
  const [keys, uiMembers] = await Promise.all([
    scanMsgKeys(),
    lib.kv('SMEMBERS', lib.UI_CHANNELS_KEY),
  ]);
  const protectedSet = new Set(
    (Array.isArray(uiMembers) ? uiMembers : []).map((c) => String(c).toLowerCase())
  );
  protectedSet.add(lib.DEFAULT_CHANNEL.toLowerCase());

  const unprotected = keys.filter((key) => {
    const channel = key.slice(MSGS_PREFIX.length);
    return channel && !protectedSet.has(channel.toLowerCase());
  });

  const candidates = [];
  if (unprotected.length) {
    // one pipeline: last element + length per key, in order.
    const commands = [];
    for (const key of unprotected) {
      commands.push(['LRANGE', key, -1, -1], ['LLEN', key]);
    }
    const results = await lib.kvPipeline(commands);
    const cutoff = now - maxAgeDays * 24 * 60 * 60 * 1000;
    unprotected.forEach((key, i) => {
      const last = results[i * 2];
      const count = Number(results[i * 2 + 1]) || 0;
      const channel = key.slice(MSGS_PREFIX.length);
      if (count === 0) {
        candidates.push({ channel, last_ts: null, count: 0 });
        return;
      }
      const lastTs = lastTsOf(Array.isArray(last) ? last[0] : null);
      if (lastTs === null) return; // unknown age: keep, always
      if (lastTs < cutoff) candidates.push({ channel, last_ts: lastTs, count });
    });
  }
  // oldest first (empty lists first) so the per-run cap drops the
  // stalest keys and leaves merely-old ones for a later run.
  candidates.sort((a, b) => (a.last_ts || 0) - (b.last_ts || 0));
  return { scanned: keys.length, candidates };
}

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
  const dryRun = body.dry_run !== false; // only explicit false deletes
  let maxAgeDays = DEFAULT_MAX_AGE_DAYS;
  if (body.max_age_days !== undefined) {
    maxAgeDays = Number(body.max_age_days);
    if (!Number.isFinite(maxAgeDays) || maxAgeDays < 1 || maxAgeDays > 3650) {
      return lib.sendError(res, 400, 'max_age_days must be between 1 and 3650');
    }
  }

  let found;
  try {
    found = await findCandidates({ maxAgeDays, now: Date.now() });
  } catch (e) {
    return lib.sendError(res, e.status || 502, 'kv unavailable');
  }
  const { scanned, candidates } = found;
  const capped = candidates.length > MAX_DELETIONS_PER_RUN;

  const deleted = [];
  if (!dryRun && candidates.length) {
    const batch = candidates.slice(0, MAX_DELETIONS_PER_RUN);
    const commands = [];
    for (const c of batch) {
      commands.push(['DEL', `${MSGS_PREFIX}${c.channel}`, `${USERS_PREFIX}${c.channel}`]);
    }
    try {
      await lib.kvPipeline(commands);
    } catch (e) {
      return lib.sendError(res, e.status || 502, 'kv unavailable');
    }
    deleted.push(...batch.map((c) => c.channel));
  }

  return lib.sendJson(res, 200, {
    ok: true,
    dry_run: dryRun,
    max_age_days: maxAgeDays,
    scanned,
    candidates,
    deleted,
    capped,
  });
};

// exported for tests; the router only uses the handler above.
module.exports._internals = { findCandidates, lastTsOf, MAX_DELETIONS_PER_RUN, DEFAULT_MAX_AGE_DAYS };
