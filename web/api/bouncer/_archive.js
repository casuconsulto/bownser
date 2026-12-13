// GET /api/bouncer/archive — ui session -> box archive service proxy.
// the kv window only holds the last MAX_HISTORY (500) messages per
// conversation; the full history lives in the archive service on the
// box (oz, dec 11, 2026: archive + searchable scrollback, don't lose
// old convo). this handler is the only bridge: the ui never talks to
// the box directly and the archive bearer token never reaches the
// browser (or the logs — errors here are fixed strings, upstream
// bodies are never echoed back).
//
//   ?mode=history&channel=<conv>&before_ts=<sec float>&limit=100
//     -> { ok, messages: [{ id, ts, channel, nick, text, type,
//          prefix, echo, is_art?, burst_count?, art_lines? }]
//          ascending, has_more }
// the upstream json is proxied verbatim on success, so art fields
// (and any future per-message fields) pass through untouched —
// the ui's archiveToMessage decides what it renders.
//   ?mode=search&q=<text>&channel=<conv, optional>&limit=50
//        &before_ts=<sec float, optional>
//     -> { ok, results: [same shape, newest first], has_more }
//   no channel on search = every conversation.
//
// ts stays in the archive contract's units (unix seconds, float) end
// to end; the ui converts to ms for rendering. a before_ts that can
// only be milliseconds (> 1e11, same rule as _lib.normalizeTs) is
// scaled down rather than rejected, so a caller speaking ms still
// lands on the right page instead of an empty one.
//
// env (provisioned in vercel, server-side only):
//   ARCHIVE_API_BASE   — e.g. https://<box>/… (no trailing slash needed)
//   ARCHIVE_API_TOKEN  — bearer for the archive service
// unset either one and this answers 503 { ok:false,
// error:'archive not configured' } — the ui degrades to "archive
// unavailable" and chat carries on untouched.

const lib = require('./_lib');

const MAX_LIMIT_HISTORY = 200;
const MAX_LIMIT_SEARCH = 100;
const MAX_Q = 200;
const UPSTREAM_TIMEOUT_MS = 8000;

function archiveConfig() {
  const base = (process.env.ARCHIVE_API_BASE || '').replace(/\/+$/, '');
  const token = process.env.ARCHIVE_API_TOKEN || '';
  return { base, token };
}

// validate + clamp the ui's params into the upstream query, or
// { error } with the message to 400 with. pure, so the tests can
// pin the clamping without a server.
function validateParams(q) {
  const mode = q.mode;
  if (mode !== 'history' && mode !== 'search') {
    return { error: 'mode must be history or search' };
  }
  const maxLimit = mode === 'history' ? MAX_LIMIT_HISTORY : MAX_LIMIT_SEARCH;
  const limitRaw = parseInt(q.limit, 10);
  const limit = Number.isFinite(limitRaw)
    ? Math.min(Math.max(limitRaw, 1), maxLimit)
    : (mode === 'history' ? 100 : 50);

  let channel = null;
  if (q.channel !== undefined && q.channel !== '') {
    channel = lib.normalizeConversation(q.channel);
    if (!channel) return { error: 'invalid channel' };
  }
  if (mode === 'history' && !channel) return { error: 'channel is required' };

  let beforeTs = null;
  if (q.before_ts !== undefined && q.before_ts !== '') {
    const n = Number(q.before_ts);
    if (!Number.isFinite(n) || n <= 0) return { error: 'invalid before_ts' };
    beforeTs = n > 1e11 ? n / 1000 : n;
  }

  let query = null;
  if (mode === 'search') {
    query = typeof q.q === 'string' ? q.q.trim().slice(0, MAX_Q) : '';
    if (!query) return { error: 'q is required' };
  }

  const params = new URLSearchParams();
  if (channel) params.set('channel', channel);
  if (beforeTs !== null) params.set('before_ts', String(beforeTs));
  params.set('limit', String(limit));
  if (query !== null) params.set('q', query);
  return { mode, channel, beforeTs, limit, q: query, params };
}

async function handler(req, res) {
  if (req.method !== 'GET') {
    res.setHeader('Allow', 'GET');
    return lib.sendError(res, 405, 'method not allowed');
  }
  if (!lib.requireUi(req, res)) return;

  const { base, token } = archiveConfig();
  if (!base || !token) return lib.sendError(res, 503, 'archive not configured');

  const v = validateParams(lib.queryOf(req));
  if (v.error) return lib.sendError(res, 400, v.error);

  const url = `${base}/archive/${v.mode}?${v.params.toString()}`;
  const ctrl = new AbortController();
  const timer = setTimeout(() => ctrl.abort(), UPSTREAM_TIMEOUT_MS);
  let upstream;
  try {
    upstream = await fetch(url, {
      headers: { Authorization: `Bearer ${token}`, Accept: 'application/json' },
      signal: ctrl.signal,
    });
  } catch (e) {
    // timeout vs unreachable box: both are "archive unavailable" to
    // the ui, but the status keeps them tellable apart in the
    // network tab. the error itself (which can carry the url) is
    // never logged or returned.
    const timedOut = e && (e.name === 'AbortError' || e.name === 'TimeoutError');
    return lib.sendError(res, timedOut ? 504 : 502, 'archive unavailable');
  } finally {
    clearTimeout(timer);
  }

  let data = null;
  try { data = await upstream.json(); } catch { data = null; }
  if (!upstream.ok || !data || data.ok !== true) {
    // upstream 4xx/5xx, a non-json body, or ok:false — one fixed
    // shape out, nothing of the upstream body (or token) leaks.
    return lib.sendError(res, 502, 'archive unavailable');
  }
  return lib.sendJson(res, 200, data);
}

module.exports = handler;
module.exports.validateParams = validateParams;
module.exports.archiveConfig = archiveConfig;
module.exports.MAX_Q = MAX_Q;
