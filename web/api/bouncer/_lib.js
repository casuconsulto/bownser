// api/bouncer/_lib.js — shared helpers for the bouncer api.
// zero dependencies: kv goes through the upstash rest api with global fetch,
// so there is no persistent tcp socket anywhere in serverless (per spec),
// and no npm install step. works with vercel kv (KV_REST_API_*) or a plain
// upstash redis database (UPSTASH_REDIS_REST_*).
//
// env:
//   KV_REST_API_URL / UPSTASH_REDIS_REST_URL
//   KV_REST_API_TOKEN / UPSTASH_REDIS_REST_TOKEN
//   BOUNCER_API_TOKEN        — daemon bearer token
//   BOUNCER_MCP_TOKEN        — casu-mcp bearer (messages/send/status
//                              via mcp.casuconsulto.click/bouncer;
//                              dedicated so revoking mcp access
//                              touches neither daemon nor ui)
//   BOUNCER_UI_PASSCODE      — ui passcode (plaintext, fallback)
//   BOUNCER_UI_PASSCODE_HASH — sha256 hex of the passcode (preferred)
//   BOUNCER_UI_SECRET        — hmac secret for session cookies (falls back
//                              to the passcode hash, then the passcode)

const crypto = require('crypto');

const MAX_HISTORY = 500;          // messages kept per channel
const MAX_TEXT = 500;             // visible chars per message (formatting excluded)
const MAX_TEXT_RAW = 2000;        // raw chars per message, irc codes included
const MAX_ART_LINES = 100;        // lines kept from one ansi art block
const MAX_ART_LINE = 600;         // raw chars per art line, codes included
const MAX_ART_TOTAL = 32 * 1024;  // raw chars across one whole art block
const MAX_BURST_COUNT = 10000;    // bound on a collapsed burst's line count
const MAX_EVENTS_PER_INGEST = 200;
const MAX_USERS_PER_CHANNEL = 1000; // nicks kept in a user-list snapshot
const MAX_LINES_PER_SEND = 20;    // lines one multiline /send may split into
const MAX_BODY_BYTES = 256 * 1024;
// 30 days, sliding: requireUi renews a session with under half
// its ttl left, so daily use never re-asks the passcode; only
// 30d idle expires (oz dec 27: daily re-entry was the bug).
// must match bownser DefaultSessionTTL — one token shape.
const SESSION_TTL_MS = 30 * 24 * 60 * 60 * 1000; // 30d
const ONLINE_MS = 60 * 1000;      // heartbeat fresher than this = online
const STALE_MS = 5 * 60 * 1000;   // ... than this = stale, else offline

const CHANNEL_RE = /^[#&][A-Za-z0-9_\-\[\]\\`^{}|]{1,50}$/;
const NICK_RE = /^[A-Za-z0-9_\-\[\]\\`^{}|]{1,32}$/;

// channel list the ui shows: only what oz explicitly joined in the ui,
// starting with #tcpdirect. the daemon's full set (bouncer:channels) is
// separate — ingest adds every channel it sees there, for history —
// so a channel the daemon happens to be in never shows up in the ui
// just because traffic arrived in it. (dec 7, 2026: oz only wants
// #tcpdirect listed unless he joins another one himself.)
const UI_CHANNELS_KEY = 'bouncer:ui-channels';
const DEFAULT_CHANNEL = '#tcpdirect';

// ---------------------------------------------------------------- kv ---

function kvConfig() {
  const url = (process.env.KV_REST_API_URL || process.env.UPSTASH_REDIS_REST_URL || '').replace(/\/$/, '');
  const token = process.env.KV_REST_API_TOKEN || process.env.UPSTASH_REDIS_REST_TOKEN || '';
  return { url, token };
}

function kvConfigured() {
  const { url, token } = kvConfig();
  return Boolean(url && token);
}

// run one or more redis commands via the rest pipeline endpoint.
// commands: array of arrays, e.g. [['SADD','bouncer:channels','#x'],['GET','bouncer:status']]
// returns the array of `result` values, in order.
async function kvPipeline(commands) {
  const { url, token } = kvConfig();
  if (!url || !token) throw Object.assign(new Error('kv not configured'), { status: 503 });
  const res = await fetch(`${url}/pipeline`, {
    method: 'POST',
    headers: { Authorization: `Bearer ${token}`, 'Content-Type': 'application/json' },
    body: JSON.stringify(commands),
  });
  if (!res.ok) throw Object.assign(new Error(`kv pipeline failed: ${res.status}`), { status: 502 });
  const data = await res.json();
  if (data.error) throw Object.assign(new Error(`kv error: ${data.error}`), { status: 502 });
  return (Array.isArray(data) ? data : [data]).map((r) => (r && 'result' in r ? r.result : r));
}

async function kv(...command) {
  const [result] = await kvPipeline([command]);
  return result;
}

// ---------------------------------------------------------------- http ---

function sendJson(res, status, obj) {
  res.setHeader('Content-Type', 'application/json');
  res.setHeader('Cache-Control', 'no-store');
  res.status(status).json(obj);
}

function sendError(res, status, message) {
  sendJson(res, status, { ok: false, error: message });
}

// read a json body. vercel pre-parses req.body for application/json, but
// fall back to reading the stream so the handlers also work under `vercel dev`
// and plain node.
async function readJson(req) {
  if (req.body !== undefined && req.body !== null) {
    if (typeof req.body === 'string') return req.body ? JSON.parse(req.body) : {};
    if (typeof req.body === 'object') return req.body;
  }
  const chunks = [];
  let size = 0;
  for await (const chunk of req) {
    size += chunk.length;
    if (size > MAX_BODY_BYTES) throw Object.assign(new Error('body too large'), { status: 413 });
    chunks.push(chunk);
  }
  const raw = Buffer.concat(chunks).toString('utf8');
  if (!raw) return {};
  return JSON.parse(raw);
}

function queryOf(req) {
  if (req.query && typeof req.query === 'object') return req.query;
  const host = req.headers.host || 'localhost';
  return Object.fromEntries(new URL(req.url || '/', `http://${host}`).searchParams);
}

// ------------------------------------------------------------- auth ---

function timingSafeEqual(a, b) {
  const ba = Buffer.from(String(a));
  const bb = Buffer.from(String(b));
  if (ba.length !== bb.length) return false;
  return crypto.timingSafeEqual(ba, bb);
}

function parseCookies(req) {
  const out = {};
  const header = req.headers.cookie || '';
  for (const part of header.split(';')) {
    const i = part.indexOf('=');
    if (i > 0) out[part.slice(0, i).trim()] = decodeURIComponent(part.slice(i + 1).trim());
  }
  return out;
}

function sessionSecret() {
  return (
    process.env.BOUNCER_UI_SECRET ||
    process.env.BOUNCER_UI_PASSCODE_HASH ||
    process.env.BOUNCER_UI_PASSCODE ||
    ''
  );
}

function signSession(exp) {
  const payload = Buffer.from(JSON.stringify({ v: 1, exp })).toString('base64url');
  const sig = crypto.createHmac('sha256', sessionSecret()).update(payload).digest('base64url');
  return `${payload}.${sig}`;
}

// sessionExp returns a valid session token's expiry (ms), else 0.
function sessionExp(token) {
  if (!token || !sessionSecret()) return 0;
  const [payload, sig] = String(token).split('.');
  if (!payload || !sig) return 0;
  const want = crypto.createHmac('sha256', sessionSecret()).update(payload).digest('base64url');
  if (!timingSafeEqual(sig, want)) return 0;
  try {
    const data = JSON.parse(Buffer.from(payload, 'base64url').toString('utf8'));
    return data.v === 1 && typeof data.exp === 'number' && data.exp > Date.now()
      ? data.exp : 0;
  } catch {
    return 0;
  }
}

function verifySession(token) {
  return sessionExp(token) > 0;
}

// renewSession slides the ui session: under half the ttl left,
// mint a fresh full-ttl token — Set-Cookie for cookie clients,
// X-Session-Token/-Exp headers for bearer clients to persist.
// a legacy 24h token renews on its first authed request after
// deploy, so the upgrade itself never re-asks the passcode.
// call only after auth succeeded; mcp/daemon tokens don't renew.
function renewSession(req, res) {
  if (!res || typeof res.setHeader !== 'function') return;
  const now = Date.now();
  const cookieExp = sessionExp(parseCookies(req).bouncer_session);
  const auth = req.headers.authorization || '';
  const bearerExp = auth.startsWith('Bearer ')
    ? sessionExp(auth.slice(7).trim()) : 0;
  const exp = cookieExp || bearerExp;
  if (!exp || exp - now >= SESSION_TTL_MS / 2) return;
  const freshExp = now + SESSION_TTL_MS;
  const token = signSession(freshExp);
  if (cookieExp) res.setHeader('Set-Cookie', sessionCookie(token, req));
  res.setHeader('X-Session-Token', token);
  res.setHeader('X-Session-Exp', String(freshExp));
}

function sessionCookie(token, req) {
  const secure = isHttps(req) ? '; Secure' : '';
  return `bouncer_session=${token}; HttpOnly; SameSite=Strict; Path=/api/bouncer; Max-Age=${SESSION_TTL_MS / 1000}${secure}`;
}

function clearSessionCookie(req) {
  const secure = isHttps(req) ? '; Secure' : '';
  return `bouncer_session=; HttpOnly; SameSite=Strict; Path=/api/bouncer; Max-Age=0${secure}`;
}

function isHttps(req) {
  const proto = req.headers['x-forwarded-proto'] || '';
  const host = req.headers.host || '';
  return proto === 'https' || (!host.startsWith('localhost') && !host.startsWith('127.'));
}

// the ui session: cookie first, bearer session token as a fallback.
// the dedicated mcp bearer (BOUNCER_MCP_TOKEN, held server-side by
// casu-mcp) is also accepted here: messages/send/status are the
// surface mcp wraps, and its token must be revocable without
// touching the daemon token or oz's ui session.
function authedUi(req) {
  const cookies = parseCookies(req);
  if (verifySession(cookies.bouncer_session)) return true;
  const auth = req.headers.authorization || '';
  if (!auth.startsWith('Bearer ')) return false;
  const presented = auth.slice(7).trim();
  if (verifySession(presented)) return true;
  const mcpToken = process.env.BOUNCER_MCP_TOKEN || '';
  return Boolean(mcpToken) && timingSafeEqual(presented, mcpToken);
}

function authedDaemon(req) {
  const token = process.env.BOUNCER_API_TOKEN || '';
  if (!token) return false;
  const auth = req.headers.authorization || '';
  if (!auth.startsWith('Bearer ')) return false;
  return timingSafeEqual(auth.slice(7).trim(), token);
}

function requireUi(req, res) {
  if (authedUi(req)) { renewSession(req, res); return true; }
  sendError(res, 401, 'unauthorized');
  return false;
}

function requireDaemon(req, res) {
  if (authedDaemon(req)) return true;
  sendError(res, 401, 'unauthorized');
  return false;
}

function passcodeMatches(passcode) {
  if (typeof passcode !== 'string' || !passcode) return false;
  const hash = process.env.BOUNCER_UI_PASSCODE_HASH;
  if (hash) {
    const digest = crypto.createHash('sha256').update(passcode).digest('hex');
    return timingSafeEqual(digest, hash.toLowerCase());
  }
  const plain = process.env.BOUNCER_UI_PASSCODE || '';
  if (!plain) return false;
  return timingSafeEqual(passcode, plain);
}

// ------------------------------------------------------- validation ---

function normalizeChannel(input) {
  if (typeof input !== 'string') return null;
  let chan = input.trim();
  if (!chan) return null;
  if (!chan.startsWith('#') && !chan.startsWith('&')) chan = `#${chan}`;
  if (!CHANNEL_RE.test(chan)) return null;
  return chan;
}

// a conversation is a channel (#chan) or a privmsg partner (a bare
// nick). channels keep their #/& prefix, nicks stay bare — a nick is
// never #-prefixed into a channel, or a dm to sq would land in #sq.
// callers that only take channels keep using normalizeChannel.
function normalizeConversation(input) {
  if (typeof input !== 'string') return null;
  const s = input.trim();
  if (!s) return null;
  if (s.startsWith('#') || s.startsWith('&')) return normalizeChannel(s);
  return validNick(s) ? s : null;
}

function isDm(conv) {
  return typeof conv === 'string' && conv.length > 0 && !conv.startsWith('#') && !conv.startsWith('&');
}

function channelKey(chan) {
  return `bouncer:msgs:${chan.toLowerCase()}`;
}

function usersKey(chan) {
  return `bouncer:users:${chan.toLowerCase()}`;
}

// user-list snapshots: { "#chan": [ { nick, modes } ] }, modes a string
// of irc channel-user mode letters (q/a/o/h/v). the prefix is derived
// here, so a daemon that sends only modes still renders right, and a
// stale prefix can never disagree with the modes it claims.
const MODE_PREFIX = { q: '~', a: '&', o: '@', h: '%', v: '+' };
function normalizeUsers(input) {
  if (!input || typeof input !== 'object' || Array.isArray(input)) return null;
  const out = {};
  for (const [rawChan, rawUsers] of Object.entries(input)) {
    const channel = normalizeChannel(rawChan);
    if (!channel || !Array.isArray(rawUsers)) continue;
    // channel identity is case-insensitive; the map key is the
    // lowercased form, matching the kv key usersKey() builds.
    const key = channel.toLowerCase();
    const users = [];
    for (const u of rawUsers) {
      if (!u || typeof u !== 'object') continue;
      if (!validNick(u.nick)) continue;
      const modes = typeof u.modes === 'string'
        ? [...new Set(u.modes.split('').filter((m) => MODE_PREFIX[m]))]
          .sort((a, b) => 'qaohv'.indexOf(a) - 'qaohv'.indexOf(b)).join('')
        : '';
      const prefix = modes ? MODE_PREFIX[modes[0]] : '';
      users.push({ nick: u.nick, modes, prefix });
      if (users.length >= MAX_USERS_PER_CHANNEL) break;
    }
    out[key] = users;
  }
  return out;
}

function validNick(nick) {
  return typeof nick === 'string' && NICK_RE.test(nick);
}

// irc formatting codes survive storage end to end (oz, dec 12, 2026:
// full color everywhere — the ui renders them, the viewer shows art
// properly colored). the set: \x02 bold, \x03 color, \x0f reset,
// \x11 monospace, \x16 reverse, \x1d italic, \x1e strike, \x1f
// underline. every other control byte is stripped — they have no
// rendering meaning here and some (bell, backspace) are pure noise.
// tab survives: it is alignment, same as leading spaces.
function stripNonIrcControls(text) {
  return text.replace(/[\x00-\x01\x04-\x08\x0a-\x0e\x10\x12-\x15\x17-\x1c\x7f]/g, '');
}

// plain-text form of a formatted string: codes gone, and a color
// code's fg[,bg] digits gone with it — "\x0304,12hi" reads "hi",
// never "04,12hi" (the digit leak). a bare \x03 resets and eats
// nothing after it; digits are only eaten as 1-2 fg, then an
// optional comma + 1-2 bg, exactly the grammar the ui parser uses,
// so strip and render always agree on what was formatting.
function stripIrcFormatting(text) {
  if (typeof text !== 'string') return '';
  return stripNonIrcControls(text)
    .replace(/\x03(?:\d{1,2}(?:,\d{1,2})?)?/g, '')
    .replace(/[\x02\x0f\x11\x16\x1d\x1e\x1f]/g, '');
}

// one message body, or null. formatting codes and leading spaces
// are preserved (alignment is content in ansi art and in the
// summary rows that stand in for it); trailing whitespace is not —
// it aligns nothing. the cap counts visible chars, so a colored
// message is not punished for its codes, but the raw length is
// capped too so codes alone can't bloat kv. whitespace-only and
// formatting-only bodies are empty, same as before.
function cleanText(text) {
  if (typeof text !== 'string') return null;
  const t = stripNonIrcControls(text).replace(/\s+$/, '');
  if (!t || t.length > MAX_TEXT_RAW) return null;
  const visible = stripIrcFormatting(t);
  if (!visible.trim() || visible.length > MAX_TEXT) return null;
  return t;
}

// the art block a collapsed burst carries: the original lines,
// codes and leading spaces and blank lines intact, bounded so one
// block can't flood kv (100 lines, 600 raw chars a line, 32k
// total). anything malformed is dropped or truncated, never fatal
// to the event carrying it — a summary row without its block still
// reads fine, a rejected message does not. returns null when there
// is no usable block at all.
function normalizeArtLines(input) {
  if (!Array.isArray(input)) return null;
  const out = [];
  let total = 0;
  for (const raw of input) {
    if (out.length >= MAX_ART_LINES || total >= MAX_ART_TOTAL) break;
    if (typeof raw !== 'string') continue;
    let line = stripNonIrcControls(raw).slice(0, MAX_ART_LINE);
    if (total + line.length > MAX_ART_TOTAL) line = line.slice(0, MAX_ART_TOTAL - total);
    total += line.length;
    out.push(line);
  }
  return out.length ? out : null;
}

function newId() {
  return crypto.randomUUID ? crypto.randomUUID() : `${Date.now()}-${crypto.randomBytes(8).toString('hex')}`;
}

// timestamps: the api speaks milliseconds, but daemons speak seconds as
// often as not. a value below 1e11 can only be seconds (ms today is ~1.8e12;
// 1e11 ms is 1973), so scale it. anything invalid or missing becomes now.
// (nov 29, 2026: the daemon sent seconds, and every message rendered as
// 12:52:22 on jan 21 1970 — the seconds-of-day preserved, the date lost.)
function normalizeTs(ts) {
  const n = Number(ts);
  if (!Number.isFinite(n) || n <= 0) return Date.now();
  if (n < 1e11) return n * 1000;
  return n;
}

// normalize one inbound event into the stored message shape, or null if bad.
// system events (join/part/quit/nick/mode/kick) carry their meaning in
// the type + nick + target, not in a text body — the daemon sends them
// with an empty text, and the old "text is required" rule dropped every
// one of them before they reached the log. so for those types an empty
// text is fine, and the display text is synthesized here, in one place,
// so the stored history reads the same no matter which client renders it.
//   join  -> "joined"            part -> "left" / "left (reason)"
//   quit  -> "quit" / "quit (reason)"
//   nick  -> "is now known as <new>"   mode -> the mode string, as sent
//   kick  -> "kicked <victim>" / "kicked <victim> (reason)"
const SYSTEM_TYPES = new Set(['join', 'part', 'quit', 'nick', 'mode', 'kick', 'system']);
function normalizeEvent(ev) {
  if (!ev || typeof ev !== 'object') return null;
  // a channel stays a channel; a bare nick is a privmsg conversation,
  // never a channel (the daemon's echo of a dm already carries the
  // bare nick as its channel); an inbound dm arrives with no channel
  // at all, and the conversation is the sender. anything else with no
  // usable channel — a notice from nickserv, a stray system event —
  // is still dropped, as before.
  const type0 = ev.type;
  const rawChan = typeof ev.channel === 'string' ? ev.channel.trim() : '';
  const nick0 = typeof ev.nick === 'string' && ev.nick ? ev.nick.slice(0, 32) : '';
  let channel = null;
  if (rawChan.startsWith('#') || rawChan.startsWith('&')) {
    channel = normalizeChannel(rawChan);
  } else if (rawChan && validNick(rawChan) && (type0 === 'privmsg' || type0 === 'action' || type0 === 'notice')) {
    channel = rawChan;
  } else if (!rawChan && (type0 === 'privmsg' || type0 === 'action') && validNick(nick0)) {
    channel = nick0;
  }
  if (!channel) return null;
  const nick = nick0 || 'unknown';
  const type = ['message', 'action', 'join', 'part', 'quit', 'nick', 'mode', 'kick', 'notice', 'system'].includes(ev.type) ? ev.type : 'message';
  const direction = ev.direction === 'out' ? 'out' : 'in';
  const ts = normalizeTs(ev.ts);
  const id = typeof ev.id === 'string' && ev.id ? ev.id.slice(0, 64) : newId();
  if (SYSTEM_TYPES.has(type)) {
    const raw = typeof ev.text === 'string' ? stripNonIrcControls(ev.text).trim() : '';
    const target = typeof ev.target === 'string' ? ev.target.slice(0, 32) : '';
    let text;
    if (type === 'join') text = 'joined';
    else if (type === 'part') text = raw ? `left (${raw})` : 'left';
    else if (type === 'quit') text = raw ? `quit (${raw})` : 'quit';
    else if (type === 'nick') text = (target || raw) ? `is now known as ${target || raw}` : 'changed nick';
    else if (type === 'mode') text = raw || 'changed modes';
    else if (type === 'kick') text = target ? (raw ? `kicked ${target} (${raw})` : `kicked ${target}`) : 'kicked someone';
    else text = raw || null;
    if (text === null) return null;
    return { id, ts, type, channel, nick, text, direction };
  }
  const text = cleanText(ev.text);
  if (text === null) return null;
  // the daemon stamps the author's role at receipt (see channel_state
  // prefix_for): a message from an op stores '@' with the row, so the
  // ui renders @nick the way a normal irc client does, even if the nick
  // is deopped later. anything but one role char is dropped, never stored.
  const prefix = typeof ev.prefix === 'string' && ev.prefix.length === 1 && '~&@%+'.includes(ev.prefix) ? ev.prefix : '';
  const msg = { id, ts, type, channel, nick, text, direction, prefix };
  // ansi art: the daemon collapses a burst of art lines into one
  // summary event carrying the original block in art_lines, so the
  // ui can link the summary to an in-place viewer. validated and
  // bounded here (see normalizeArtLines); a bad block is dropped,
  // never a reason to reject the summary itself. is_art is a real
  // boolean or it is derived from a usable block; burst_count is
  // the daemon's count of collapsed lines, clamped to a sane bound.
  const artLines = normalizeArtLines(ev.art_lines);
  if (artLines) msg.art_lines = artLines;
  if (typeof ev.is_art === 'boolean') msg.is_art = ev.is_art;
  else if (artLines) msg.is_art = true;
  const burst = Number(ev.burst_count);
  if (Number.isFinite(burst) && burst > 0) {
    msg.burst_count = Math.min(Math.floor(burst), MAX_BURST_COUNT);
  }
  return msg;
}

function statusOf(raw) {
  let s = null;
  try { s = raw ? JSON.parse(raw) : null; } catch { s = null; }
  const ts = s && Number.isFinite(Number(s.ts)) ? Number(s.ts) : null;
  const ageMs = ts ? Date.now() - ts : null;
  const online = ageMs !== null && ageMs <= ONLINE_MS;
  const stale = ageMs !== null && ageMs > ONLINE_MS && ageMs <= STALE_MS;
  return {
    nick: (s && s.nick) || null,
    server: (s && s.server) || null,
    ts,
    ageMs,
    online,
    stale,
    state: online ? 'online' : stale ? 'stale' : 'offline',
  };
}

module.exports = {
  MAX_HISTORY, MAX_TEXT, MAX_TEXT_RAW, MAX_ART_LINES, MAX_ART_LINE, MAX_ART_TOTAL, MAX_BURST_COUNT,
  MAX_EVENTS_PER_INGEST, MAX_USERS_PER_CHANNEL, MAX_LINES_PER_SEND, SESSION_TTL_MS,
  UI_CHANNELS_KEY, DEFAULT_CHANNEL,
  kv, kvPipeline, kvConfigured,
  sendJson, sendError, readJson, queryOf,
  timingSafeEqual, parseCookies, signSession, verifySession, sessionExp, renewSession,
  sessionCookie, clearSessionCookie, isHttps,
  authedUi, authedDaemon, requireUi, requireDaemon, passcodeMatches,
  normalizeChannel, normalizeConversation, isDm, channelKey, usersKey, validNick, cleanText, stripIrcFormatting, normalizeArtLines, newId, normalizeEvent, normalizeUsers, normalizeTs, statusOf,
};
