// bouncer ui — plain js, no framework, no build step.
// talks only to same-origin /api/bouncer/*, session via HttpOnly cookie.
// polling: 1750ms while the tab is visible, 10000ms while hidden.
'use strict';

const API = '/api/bouncer';
const POLL_VISIBLE_MS = 1750;
const POLL_HIDDEN_MS = 10000;

const $ = (id) => document.getElementById(id);
const loginView = $('loginView'), appView = $('appView');
const loginForm = $('loginForm'), passcodeInput = $('passcode'), loginError = $('loginError');
const channelList = $('channelList'), logEl = $('log'), emptyState = $('emptyState');
const userList = $('userList'), userCount = $('userCount'), userMeta = $('userMeta'), userEmpty = $('userEmpty');
const usersPanel = $('usersPanel'), usersToggle = $('usersToggle');
const composer = $('composer'), msgInput = $('msgInput'), chanLabel = $('chanLabel'), sendBtn = $('sendBtn');
const chatPanel = $('chatPanel'), attachBtn = $('attachBtn'), fileInput = $('fileInput'), attachPreview = $('attachPreview');
const joinForm = $('joinForm'), joinInput = $('joinInput');
const statusPill = $('statusPill'), statusMeta = $('statusMeta'), logoutBtn = $('logoutBtn');
const refreshBtn = $('refreshBtn');
const pushBtn = $('pushBtn'), pushStatus = $('pushStatus');
const ctxMenu = $('ctxMenu');

// a conversation is a channel (#chan) or a privmsg partner (a bare
// nick). the server stores both in the same list, so the client
// tells them apart by the #/& prefix — same rule as the api.
function isDm(conv) {
  return typeof conv === 'string' && conv.length > 0 && !conv.startsWith('#') && !conv.startsWith('&');
}

let channels = [];
let current = null;          // current channel name
let lastId = null;           // id of newest message rendered (for ?after=)
let lastTs = 0;
let seenIds = new Set();
let pending = [];            // optimistic own messages awaiting the daemon echo
let pollTimer = null;
let authed = false;
let uploadBusy = false;     // a file upload is in flight — the status line is its, not push's
let sendBusy = false;       // a text+files send is in flight — one atomic send, no re-submit mid-flight
let pendingFiles = [];       // staged attachments: [{file, url, peaks}] — url is the preview object url (images + video), peaks the waveform for audio
let mentionNick = null;      // the mention the composer currently carries, if any — the durable state behind the "nick: " in the box
let describeImages = false;  // image descriptions are opt-in — off by default, persisted
try { describeImages = localStorage.getItem('describeImages') === '1'; } catch { /* no storage */ }

// font choice: gohu is the default, system mono is the fallback; the
// choice persists in localStorage and is applied on load. adding a
// font later is one @font-face + one :root[data-font] rule in
// fonts.css + one <option> in the settings panel.
const FONT_KEY = 'hardchatsFont';
const FONT_DEFAULT = 'gohu';
const FONTS = ['gohu', '3270', 'bigblueterm', 'daddytimemono', 'departuremono', 'fantasquesansm', 'hack', 'heavydata', 'hurmit', 'iosevkatermslab', 'lekton', 'monofur', 'monoid', 'mononoki', 'mplus', 'opendyslexic', 'profont', 'proggyclean', 'shuretechmono', 'terminess', 'system'];
function storedFont() {
  // raw stored value, or null when nothing was ever picked — null is
  // distinct from an invalid value, so init can tell "no pick yet"
  // (keep the theme's preferred font) from "a stale pick" (gohu).
  try { return localStorage.getItem(FONT_KEY); } catch { return null; }
}
function applyFont(name) {
  if (name === null || name === undefined) return;
  const value = FONTS.includes(name) ? name : FONT_DEFAULT;
  document.documentElement.dataset.font = value;
  const sel = document.getElementById('fontSelect');
  if (sel) sel.value = value;
  try { localStorage.setItem(FONT_KEY, value); } catch { /* no storage */ }
}

// theme choice: a theme is a whole look (a reskin — chrome, borders,
// textures, motion in style.css + hub-bg.css), a palette is the color
// scheme inside it (themes.css, generated). any theme may have
// palettes; the palette select only shows when the current theme has
// more than one. the font follows the theme: each theme has a
// preferred font, and picking a theme switches to it; a manual font
// pick after that sticks until the next theme change. everything
// persists in localStorage.
const THEME_KEY = 'hardchatsTheme';
const PALETTE_KEY = 'hardchatsPalette';
const SCHEME_KEY = 'hardchatsScheme'; // legacy: migrated once into hardchatsPalette
const THEMES = ['phosphor', 'bbs', 'terminal', 'hub'];
const THEME_FONTS = { phosphor: 'gohu', bbs: 'bigblueterm', terminal: 'mononoki', hub: 'gohu' };
// palettes per theme. terminal keeps its 34 iterm2 schemes; phosphor
// gets the classic P1/P3/P4 phosphors; bbs gets four classic BBS
// grounds; hub has none — its palette IS the site language.
const PALETTES = {
  phosphor: [
    { slug: 'p1-green', label: 'P1 green' },
    { slug: 'p3-amber', label: 'P3 amber' },
    { slug: 'p4-white', label: 'P4 white' },
  ],
  bbs: [
    { slug: 'bbs-amber', label: 'Amber' },
    { slug: 'bbs-green', label: 'Green' },
    { slug: 'bbs-ice', label: 'Ice' },
    { slug: 'bbs-magenta', label: 'Magenta' },
  ],
  terminal: [
    { slug: 'solarized-dark', label: 'Solarized Dark', group: 'dark' },
    { slug: 'monokai', label: 'Monokai', group: 'dark' },
    { slug: 'dracula', label: 'Dracula', group: 'dark' },
    { slug: 'nord', label: 'Nord', group: 'dark' },
    { slug: 'gruvbox-dark', label: 'Gruvbox Dark', group: 'dark' },
    { slug: 'one-dark', label: 'One Dark', group: 'dark' },
    { slug: 'tokyo-night', label: 'Tokyo Night', group: 'dark' },
    { slug: 'catppuccin-mocha', label: 'Catppuccin Mocha', group: 'dark' },
    { slug: 'catppuccin-macchiato', label: 'Catppuccin Macchiato', group: 'dark' },
    { slug: 'catppuccin-frappe', label: 'Catppuccin Frappe', group: 'dark' },
    { slug: 'everforest-dark', label: 'Everforest Dark', group: 'dark' },
    { slug: 'kanagawa', label: 'Kanagawa', group: 'dark' },
    { slug: 'night-owl', label: 'Night Owl', group: 'dark' },
    { slug: 'ayu-dark', label: 'Ayu Dark', group: 'dark' },
    { slug: 'ayu-mirage', label: 'Ayu Mirage', group: 'dark' },
    { slug: 'rose-pine', label: 'Rosé Pine', group: 'dark' },
    { slug: 'rose-pine-moon', label: 'Rosé Pine Moon', group: 'dark' },
    { slug: 'oxocarbon', label: 'Oxocarbon', group: 'dark' },
    { slug: 'tomorrow-night', label: 'Tomorrow Night', group: 'dark' },
    { slug: 'tomorrow-night-bright', label: 'Tomorrow Night Bright', group: 'dark' },
    { slug: 'tango-dark', label: 'Tango Dark', group: 'dark' },
    { slug: 'ubuntu', label: 'Ubuntu', group: 'dark' },
    { slug: 'afterglow', label: 'Afterglow', group: 'dark' },
    { slug: 'argonaut', label: 'Argonaut', group: 'dark' },
    { slug: 'atom', label: 'Atom', group: 'dark' },
    { slug: 'batman', label: 'Batman', group: 'dark' },
    { slug: 'solarized-light', label: 'Solarized Light', group: 'light' },
    { slug: 'gruvbox-light', label: 'Gruvbox Light', group: 'light' },
    { slug: 'one-light', label: 'One Light', group: 'light' },
    { slug: 'catppuccin-latte', label: 'Catppuccin Latte', group: 'light' },
    { slug: 'everforest-light', label: 'Everforest Light', group: 'light' },
    { slug: 'kanagawa-lotus', label: 'Kanagawa Lotus', group: 'light' },
    { slug: 'ayu-light', label: 'Ayu Light', group: 'light' },
    { slug: 'rose-pine-dawn', label: 'Rosé Pine Dawn', group: 'light' },
  ],
  hub: [],
};
const THEME_DEFAULT_PALETTE = { phosphor: 'p1-green', bbs: 'bbs-amber', terminal: 'solarized-dark', hub: null };
function storedTheme() {
  try { return localStorage.getItem(THEME_KEY) || 'phosphor'; } catch { return 'phosphor'; }
}
function storedPalette() {
  try { return localStorage.getItem(PALETTE_KEY); } catch { return null; }
}
function migrateScheme() {
  // one-time: the old hardchatsScheme value (a terminal scheme slug)
  // becomes the palette, so existing terminal users keep their
  // scheme instead of resetting to solarized-dark. the legacy key
  // is removed either way.
  try {
    const old = localStorage.getItem(SCHEME_KEY);
    if (old) {
      if (!localStorage.getItem(PALETTE_KEY) && PALETTES.terminal.some((p) => p.slug === old)) localStorage.setItem(PALETTE_KEY, old);
      localStorage.removeItem(SCHEME_KEY);
    }
  } catch { /* no storage */ }
}
function paletteList(theme) { return PALETTES[theme] || []; }
function buildPaletteOptions(theme) {
  const sel = document.getElementById('paletteSelect');
  if (!sel) return;
  sel.textContent = '';
  const groups = {};
  for (const p of paletteList(theme)) {
    const g = p.group || '';
    if (g && !groups[g]) {
      groups[g] = document.createElement('optgroup');
      groups[g].label = g;
      sel.appendChild(groups[g]);
    }
    const opt = document.createElement('option');
    opt.value = p.slug;
    opt.textContent = p.label;
    if (g) groups[g].appendChild(opt);
    else sel.appendChild(opt);
  }
}
function applyPalette(name, persist) {
  // resolves the name against the CURRENT theme's palettes; a name
  // that belongs to another theme falls back to this theme's default
  // WITHOUT persisting, so switching themes never clobbers the stored
  // palette of the theme you came from (switching back restores it).
  const theme = document.documentElement.dataset.theme || 'phosphor';
  const list = paletteList(theme);
  const value = list.some((p) => p.slug === name) ? name : THEME_DEFAULT_PALETTE[theme];
  if (value) {
    document.documentElement.dataset.palette = value;
    if (persist) {
      try { localStorage.setItem(PALETTE_KEY, value); } catch { /* no storage */ }
    }
  } else {
    delete document.documentElement.dataset.palette;
  }
  const sel = document.getElementById('paletteSelect');
  if (sel) sel.value = value || '';
}
function applyTheme(name) {
  const value = THEMES.includes(name) ? name : 'phosphor';
  document.documentElement.dataset.theme = value;
  const sel = document.getElementById('themeSelect');
  if (sel) sel.value = value;
  const row = document.getElementById('paletteRow');
  if (row) row.hidden = paletteList(value).length <= 1;
  // the font follows the theme: switch to this theme's preferred font.
  // a manual font pick afterwards persists until the next theme change.
  applyFont(THEME_FONTS[value]);
  buildPaletteOptions(value);
  applyPalette(storedPalette(), false);
  // leaving the hub theme stills its living background (the system's
  // own off-switch); entering it loads the hub scripts once.
  if (value === 'hub') {
    document.body.classList.remove('bg-off');
    if (window.__hardchatsHubBg) window.__hardchatsHubBg.ensure();
  } else {
    document.body.classList.add('bg-off');
  }
  try { localStorage.setItem(THEME_KEY, value); } catch { /* no storage */ }
}
let selfNick = null;         // daemon nick, from the status pill — "you" in the user list
let usersUpdatedAt = null;   // ts of the user-list snapshot currently shown
// channel a notification tap (or a ?channel= link) asked for, applied
// once the app is actually showing a channel list — after login, if
// the tap landed while logged out.
let pendingChannel = null;
try {
  const q = new URLSearchParams(window.location.search).get('channel');
  if (q) pendingChannel = q;
} catch { /* no channel param: first channel wins, as before */ }

async function api(path, opts) {
  const res = await fetch(API + path, Object.assign({ credentials: 'same-origin' }, opts || {}));
  let data = null;
  try { data = await res.json(); } catch { /* non-json body */ }
  return { res, data };
}

function fmtTime(ts) {
  const d = new Date(ts);
  return d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: '2-digit', hour12: false });
}

function nickColor(nick) {
  // stable hue per nick from the neon trio + amber, hashed, not random.
  const palette = ['#39ff6a', '#22d3ee', '#ff2e88', '#ffb000', '#c9e8cf'];
  let h = 0;
  for (const ch of nick) h = (h * 31 + ch.charCodeAt(0)) >>> 0;
  return palette[h % palette.length];
}

const SYS_TYPES = new Set(['join', 'part', 'quit', 'nick', 'mode', 'kick', 'system']);

// linkifyText — pure function (no dom): escape the text, then wrap
// http(s):// and www. urls in anchors that open in a new tab. the
// href is built only from the matched url, so no other scheme can
// sneak in (no javascript:); the regex excludes quotes, angle
// brackets and whitespace, so a url can never break out of its
// attribute. trailing punctuation (.,;:!?) and an unbalanced closer
// stay outside the link — "see https://x.example/a." links the url,
// not the full stop. www. links get an https:// href.
function escapeHtml(s) {
  return s.replace(/&/g, '&amp;').replace(/</g, '&lt;').replace(/>/g, '&gt;').replace(/"/g, '&quot;');
}
function linkifyText(text) {
  const urlRe = /\b(?:https?:\/\/|www\.)[^\s<>"']+/gi;
  const closers = { ')': '(', ']': '[', '}': '{' };
  let out = '';
  let last = 0;
  let m;
  while ((m = urlRe.exec(text)) !== null) {
    let url = m[0];
    // strip trailing punctuation / unbalanced closers from the match;
    // the stripped suffix stays in the text after the link, it is not
    // dropped — "see https://x/a." keeps its full stop.
    while (url.length && /[.,;:!?]/.test(url[url.length - 1])) url = url.slice(0, -1);
    while (url.length) {
      const c = url[url.length - 1];
      const open = closers[c];
      if (!open) break;
      const opens = (url.match(new RegExp('\\' + open, 'g')) || []).length;
      const closes = (url.match(new RegExp('\\' + c, 'g')) || []).length;
      if (closes > opens) url = url.slice(0, -1); else break;
    }
    const href = url.startsWith('www.') ? 'https://' + url : url;
    out += escapeHtml(text.slice(last, m.index));
    out += '<a href="' + escapeHtml(href) + '" target="_blank" rel="noopener noreferrer">' + escapeHtml(url) + '</a>';
    out += escapeHtml(m[0].slice(url.length));
    last = m.index + m[0].length;
  }
  out += escapeHtml(text.slice(last));
  return out;
}

function renderMessage(m) {
  const row = document.createElement('div');
  row.className = 'msg' + (m.type === 'action' ? ' action' : '') + (m.direction === 'out' ? ' out' : '') + (SYS_TYPES.has(m.type) ? ' sys' : '');
  row.dataset.id = m.id;
  // tappable rows: an inbound chat row carries its author's nick, so a
  // tap can mention them. system lines have no one to address, own
  // rows are you, and mentioning yourself is never useful.
  if (m.direction !== 'out' && !SYS_TYPES.has(m.type) && m.nick && m.nick !== selfNick) row.dataset.nick = m.nick;

  const ts = document.createElement('span');
  ts.className = 'ts';
  ts.textContent = fmtTime(m.ts);
  const nick = document.createElement('span');
  nick.className = 'nick';
  nick.textContent = m.direction === 'out' ? 'you' : m.nick;
  if (m.direction !== 'out' && !SYS_TYPES.has(m.type)) nick.style.color = nickColor(m.nick);
  const body = document.createElement('span');
  body.className = 'body';
  // the role prefix is stamped on the row by the daemon at receipt, so
  // a message from an op reads @oz — parity with a normal irc client,
  // and the stored row keeps the role its author had when it arrived.
  // system lines stay plain: they describe the change itself.
  const prefix = (m.direction !== 'out' && !SYS_TYPES.has(m.type) && m.prefix) ? m.prefix : '';
  // linkified, not plain text: urls in the message become tappable
  // anchors that open in a new tab. linkifyText escapes everything
  // first, so this innerHTML carries no markup from the message itself.
  body.innerHTML = linkifyText(m.type === 'action' ? `* ${prefix}${m.nick} ${m.text}` : m.text);

  // actions are one line, not a nick column plus a body that repeats
  // the handle: "* @nick does the thing", the whole line in the action
  // color. (before this the row read "nick * nick text" — the handle
  // twice.)
  if (m.type === 'action') {
    row.append(ts, body);
  } else if (prefix) {
    const pre = document.createElement('span');
    pre.className = 'mprefix tier-' + (MODE_TIER[prefix] || 'plain');
    pre.textContent = prefix;
    row.append(ts, pre, nick, body);
  } else {
    row.append(ts, nick, body);
  }
  return row;
}

function nearBottom() {
  return logEl.scrollHeight - logEl.scrollTop - logEl.clientHeight < 80;
}

function appendMessages(msgs) {
  if (!msgs.length) return;
  const stick = nearBottom();
  for (const m of msgs) {
    if (seenIds.has(m.id)) continue;
    seenIds.add(m.id);
    lastId = m.id;
    if (m.ts > lastTs) lastTs = m.ts;
    // an inbound message matching something you just sent is the daemon's
    // echo of it, not a second message: drop the optimistic "you" row and
    // render the echo in its place, under the nick that relayed it. the
    // echo is the confirmed copy, so it takes the row's spot.
    // matching is by channel + text only — the echo's timestamp comes
    // from the daemon's clock and can't be trusted to sit near the send
    // time (nov 29: the daemon sent seconds, the echo looked 56 years
    // old, and the old ts-windowed match never fired). the previous
    // version removed the pending row AND skipped the echo, so the
    // message vanished until reload — that was the bug.
    const pi = pending.findIndex((p) => p.channel === m.channel && p.text === m.text);
    if (pi >= 0) {
      const row = logEl.querySelector(`[data-pending="${pending[pi].id}"]`);
      if (row) row.remove();
      pending.splice(pi, 1);
    }
    logEl.appendChild(renderMessage(m));
  }
  emptyState.hidden = logEl.children.length > 0;
  if (stick) logEl.scrollTop = logEl.scrollHeight;
}

function renderPending(p) {
  const row = renderMessage({ id: p.id, ts: p.ts, type: p.kind === 'action' ? 'action' : 'message', channel: p.channel, nick: 'you', text: p.text, direction: 'out' });
  row.classList.add('pending');
  row.dataset.pending = p.id;
  logEl.appendChild(row);
  emptyState.hidden = true;
  logEl.scrollTop = logEl.scrollHeight;
}

// a slash command is not a chat message: it renders as a dimmed
// system line — » /np — never as a "you: /np" row. local only, no
// pending id: the daemon never echoes a consumed command back, and
// nothing in the poll path ever removes a row that isn't pending.
function renderCommandEcho(text) {
  const row = document.createElement('div');
  row.className = 'msg sys cmd';
  const ts = document.createElement('span');
  ts.className = 'ts';
  ts.textContent = fmtTime(Date.now());
  const body = document.createElement('span');
  body.className = 'body';
  body.textContent = '» ' + text;
  row.append(ts, body);
  logEl.appendChild(row);
  emptyState.hidden = true;
  logEl.scrollTop = logEl.scrollHeight;
}

function renderChannels() {
  channelList.innerHTML = '';
  if (!channels.length) {
    const li = document.createElement('li');
    li.className = 'none';
    li.textContent = 'no channels yet — /join #one';
    channelList.appendChild(li);
    return;
  }
  for (const ch of channels) {
    const li = document.createElement('li');
    if (ch === current) li.className = 'active';
    if (isDm(ch)) li.className += (li.className ? ' ' : '') + 'dm';
    // the row carries its conversation for the right-click menu —
    // the list is rebuilt on every poll, so the menu reads the row,
    // never a stale closure.
    li.dataset.conv = ch;
    const b = document.createElement('button');
    b.type = 'button';
    b.textContent = ch;
    b.addEventListener('click', () => switchChannel(ch));
    li.appendChild(b);
    channelList.appendChild(li);
  }
}

function renderStatus(status) {
  if (!status) return;
  statusPill.className = 'pill ' + status.state;
  statusPill.textContent = '● ' + status.state;
  if (status.nick) selfNick = status.nick.toLowerCase();
  const bits = [];
  if (status.nick) bits.push(status.nick);
  if (status.server) bits.push(status.server);
  if (status.ts) bits.push('seen ' + Math.max(0, Math.round((Date.now() - status.ts) / 1000)) + 's ago');
  statusMeta.textContent = bits.join(' · ');
}

// the user list, from the separate /users endpoint. this replaces the
// whole list from every response — never an incremental patch — so what
// is on screen is the daemon's last snapshot, or an empty list when
// nothing has been reported yet. a failed poll keeps the old list up
// rather than flashing it away; switching channels clears it first,
// so one channel's users are never shown as another channel's.
const MODE_RANK = { '~': 0, '&': 1, '@': 2, '%': 3, '+': 4, '': 5 };
const MODE_TIER = { '~': 'owner', '&': 'admin', '@': 'op', '%': 'hop', '+': 'voice', '': 'plain' };

function renderUsers(data) {
  const users = (data && Array.isArray(data.users)) ? [...data.users] : [];
  users.sort((a, b) => (MODE_RANK[a.prefix || ''] - MODE_RANK[b.prefix || '']) || a.nick.toLowerCase().localeCompare(b.nick.toLowerCase()));
  usersUpdatedAt = data && data.updatedAt ? data.updatedAt : null;
  userList.innerHTML = '';
  for (const u of users) {
    const li = document.createElement('li');
    const tier = MODE_TIER[u.prefix || ''] || 'plain';
    li.className = 'tier-' + tier + (selfNick && u.nick.toLowerCase() === selfNick ? ' self' : '');
    const pre = document.createElement('span');
    pre.className = 'uprefix';
    pre.textContent = u.prefix || '';
    const name = document.createElement('span');
    name.className = 'uname';
    name.textContent = u.nick;
    li.append(pre, name);
    userList.appendChild(li);
  }
  userCount.textContent = users.length ? `(${users.length})` : '';
  userEmpty.hidden = users.length > 0;
  userMeta.textContent = usersUpdatedAt
    ? 'updated ' + Math.max(0, Math.round((Date.now() - usersUpdatedAt) / 1000)) + 's ago'
    : 'no snapshot yet';
}

async function pollUsers() {
  if (!authed || !current || isDm(current)) return; // a privmsg has no user list
  const { res, data } = await api('/users?channel=' + encodeURIComponent(current));
  if (res.status === 401) { showLogin(); return; }
  // a transient error keeps the old list; a hard error (400/502) says
  // so in the meta line instead of silently showing a stale list as
  // current — a broken /users route should be visible, not invisible.
  if (!data || !data.ok) {
    if (data && data.error) userMeta.textContent = 'user list unavailable';
    return;
  }
  renderUsers(data);
}

function showLogin() {
  authed = false;
  loginView.hidden = false;
  appView.hidden = true;
  logoutBtn.hidden = true;
  pushBtn.hidden = true;
  pushStatus.hidden = true;
  clearPending(); // staged attachments don't survive a logout
  mentionNick = null; // neither does the mention
  stopPolling();
  passcodeInput.focus();
}

function showApp() {
  authed = true;
  loginView.hidden = true;
  appView.hidden = false;
  logoutBtn.hidden = false;
  // on a phone the user list starts collapsed — the log is the point,
  // the list is one tap away on the toggle.
  if (window.matchMedia('(max-width: 700px)').matches) {
    usersPanel.classList.add('collapsed');
    usersToggle.setAttribute('aria-expanded', 'false');
  }
  msgInput.focus();
  initPush();
}

async function bootstrap() {
  const { res, data } = await api('/messages');
  if (res.status === 401 || !data || !data.ok) { showLogin(); return; }
  channels = data.channels || [];
  renderStatus(data.status);
  renderChannels();
  showApp();
  // a notification tap / deep link wins over "first channel". if the
  // requested channel isn't in the list yet, switchChannel adds it.
  if (!current && pendingChannel) {
    const target = pendingChannel;
    pendingChannel = null;
    switchChannel(target);
  } else if (!current && channels.length) switchChannel(channels[0]);
  startPolling();
}

async function poll() {
  if (!authed) return;
  const q = current ? `?channel=${encodeURIComponent(current)}&limit=100${lastId ? '&after=' + encodeURIComponent(lastId) : ''}` : '';
  const { res, data } = await api('/messages' + q);
  if (res.status === 401) { showLogin(); return; }
  if (!data || !data.ok) return; // transient kv/server error: keep polling
  if (data.channels) {
    channels = data.channels;
    // the conversation on screen stays listed even if the server
    // hasn't caught up with it yet (a /msg send lands in the list a
    // poll behind the switch into it) — the list is the server's,
    // plus wherever you're standing.
    if (current && !channels.includes(current)) channels = [...channels, current].sort();
    renderChannels();
  }
  renderStatus(data.status);
  if (data.messages) appendMessages(data.messages);
}

function startPolling() {
  stopPolling();
  const tick = async () => {
    // a single rejected fetch used to kill the loop outright — the
    // setTimeout below never ran, so the page looked alive (old rows
    // stay up) while nothing new ever arrived, including the user
    // list. the next tick is now scheduled no matter what, so a
    // transient network blip can stale one poll, never the page.
    try {
      await poll();
      await pollUsers();
    } finally {
      pollTimer = setTimeout(tick, document.hidden ? POLL_HIDDEN_MS : POLL_VISIBLE_MS);
    }
  };
  pollTimer = setTimeout(tick, POLL_VISIBLE_MS);
}

function stopPolling() {
  if (pollTimer) { clearTimeout(pollTimer); pollTimer = null; }
}

document.addEventListener('visibilitychange', () => {
  // next tick picks up the new interval; also poll immediately on return.
  if (!document.hidden && authed) poll();
});

function switchChannel(ch) {
  if (!channels.includes(ch)) channels = [...channels, ch].sort();
  current = ch;
  lastId = null;
  lastTs = 0;
  seenIds = new Set();
  pending = [];
  clearPending(); // staged attachments belong to the old channel
  mentionNick = null; // so does the mention
  logEl.innerHTML = '';
  emptyState.hidden = false;
  chanLabel.textContent = ch;
  // a privmsg has no membership list — the user panel hides and the
  // log takes the whole pane; a channel brings it back.
  chatPanel.classList.toggle('no-users', isDm(ch));
  // keep the url honest so a reload, a copy-paste, or a service-worker
  // navigate lands back on this channel, not the first one.
  try {
    const u = new URL(window.location.href);
    u.searchParams.set('channel', ch);
    history.replaceState(null, '', u.toString());
  } catch { /* url sync is best-effort */ }
  renderChannels();
  renderUsers(null); // clear the old channel's list at once; the poll refills it
  poll();
  pollUsers();
}

// a notification tap on an already-open tab: the service worker tells
// the live page to switch, instead of opening a second tab. if we're
// on the login screen, remember it and apply it after login.
if ('serviceWorker' in navigator) {
  navigator.serviceWorker.addEventListener('message', (event) => {
    const d = event.data || {};
    if (d.type !== 'hardchats:open-channel' || !d.channel) return;
    if (!authed) { pendingChannel = d.channel; return; }
    pendingChannel = null;
    switchChannel(d.channel);
    msgInput.focus();
  });
}

async function sendCurrent(kind, text, channel) {
  const { res, data } = await api('/send', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ channel: channel || current, text, kind }),
  });
  if (res.status === 401) { showLogin(); return false; }
  if (!data || !data.ok) {
    alert('send failed: ' + (data && data.error ? data.error : res.status));
    return false;
  }
  return true;
}

// ------------------------------------------------- conversation actions --
// one implementation each for the slash commands and the right-click
// menu, so the two can never drift apart.

// open (or switch to) a privmsg conversation with a nick.
function openDm(nick) {
  switchChannel(nick);
}

// leave a channel: the daemon parts it, the server drops it from the
// list. if it was the one on screen, land on #tcpdirect when it's
// still listed, else the first remaining conversation, else
// #tcpdirect as a home base (the server re-seeds it on the next poll).
async function partChannel(target) {
  const wasCurrent = target === current;
  if (!(await sendCurrent('part', '', target))) return false;
  channels = channels.filter((c) => c !== target);
  renderChannels();
  if (wasCurrent) {
    if (channels.includes('#tcpdirect')) switchChannel('#tcpdirect');
    else if (channels.length) switchChannel(channels[0]);
    else switchChannel('#tcpdirect');
  }
  return true;
}

// close a privmsg conversation: no irc traffic (you can't part a
// query), just drop it from the list. same landing rules as part.
async function closeConversation(nick) {
  const wasCurrent = nick === current;
  if (!(await sendCurrent('close', '', nick))) return false;
  channels = channels.filter((c) => c !== nick);
  renderChannels();
  if (wasCurrent) {
    if (channels.includes('#tcpdirect')) switchChannel('#tcpdirect');
    else if (channels.length) switchChannel(channels[0]);
    else switchChannel('#tcpdirect');
  }
  return true;
}

// the composer is a textarea now: enter sends, shift+enter adds a
// line. a multiline send goes to the api as one post and comes back as
// one outbox item per line, so the optimistic rows are per line too —
// same split the api applies (trim, drop empties), so each row matches
// exactly one daemon echo and the pending-match logic stays per line.
function autoGrow() {
  msgInput.style.height = 'auto';
  msgInput.style.height = Math.min(msgInput.scrollHeight, 132) + 'px';
}

// the send button is only usable when there's something to send —
// text in the box, or a staged file. otherwise it's darkened and
// untappable, so it can't be hit by accident on an empty composer.
function updateSendState() {
  sendBtn.disabled = sendBusy || !(msgInput.value.trim() || pendingFiles.length);
}

msgInput.addEventListener('input', autoGrow);
msgInput.addEventListener('input', updateSendState);
msgInput.addEventListener('keydown', (e) => {
  if (e.key === 'Enter' && !e.shiftKey) {
    e.preventDefault();
    composer.requestSubmit();
  }
});

// ------------------------------------------------------- tap to mention --
// every message row is tappable: tap one and its author lands in the
// composer as a mention ("nick: "). one mention at a time, held in
// mentionNick — the durable state — and rendered into the box from
// that state; tapping another row replaces it, never stacks. the
// mention is parsed back out of the text too (a leading "word: " is
// the mention slot), so the box and the state can't drift apart: the
// state says what the mention IS, the text shows it.
function mentionPrefix(nick) { return nick + ': '; }

function stripMention(text, nick) {
  const prefix = mentionPrefix(nick);
  return text.startsWith(prefix) ? text.slice(prefix.length) : text;
}

function stripLeadingMention(text) {
  // any leading "word: " is a mention, whoever put it there — a
  // hand-typed "bob: hi" gets replaced just like a tapped one, so a
  // tap never stacks a second mention onto the first.
  return text.replace(/^[^\s:]+:\s?/, '');
}

function setMention(nick) {
  if (!nick || !current || isDm(current)) return; // mentioning the one person in a dm is noise
  const body = stripLeadingMention(msgInput.value);
  // a slash command and a mention don't mix — leave the command alone.
  if (body.trimStart().startsWith('/')) return;
  mentionNick = nick;
  msgInput.value = mentionPrefix(nick) + body;
  autoGrow();
  updateSendState();
  msgInput.focus();
  msgInput.setSelectionRange(msgInput.value.length, msgInput.value.length);
}

function reconcileMention() {
  // the box is editable: if the text no longer starts with the mention
  // prefix, the user deleted it by hand and the state goes with it.
  if (mentionNick && !msgInput.value.startsWith(mentionPrefix(mentionNick))) mentionNick = null;
}

msgInput.addEventListener('input', reconcileMention);

logEl.addEventListener('click', (e) => {
  if (e.target.closest('a')) return; // links follow the link, not a mention
  const sel = window.getSelection();
  if (sel && !sel.isCollapsed) return; // selecting text is not a tap
  const row = e.target.closest('.msg');
  const nick = row && row.dataset.nick;
  if (!nick) return;
  setMention(nick);
});

composer.addEventListener('submit', async (e) => {
  e.preventDefault();
  if (!current) return;
  if (sendBusy) return; // one send at a time — a second enter mid-upload waits, it doesn't eat the new text
  const channel = current; // the send belongs to the channel it was typed in, even if he switches mid-upload
  const raw = msgInput.value.trim();
  if (!raw && !pendingFiles.length) return;
  msgInput.value = '';
  autoGrow();
  updateSendState();
  // the mention is spent on send either way — the composer clears.
  // commands are detected on the text with the mention stripped, so a
  // tapped mention in front of "/join #x" doesn't break the command;
  // plain messages keep the mention, where it IS the address.
  const mention = mentionNick;
  mentionNick = null;
  const body = mention ? stripMention(raw, mention) : raw;

  // any send with staged files uploads them first and sends their
  // messages — image first, then the text or command — so enter
  // always cleans the input area out. a failed file comes back into
  // the composer for retry. sendBusy stays set until the whole send
  // is done.
  const hasFiles = pendingFiles.length > 0;
  if (hasFiles) { sendBusy = true; updateSendState(); }
  try {
    if (hasFiles) {
      const items = await uploadPendingFiles();
      await sendFileTexts(items, channel);
    }
    if (!raw) return;
    // slash commands are single-line only: a multiline paste starting
    // with /join is a message, not a command.
    if (!body.includes('\n') && body.startsWith('/join ')) {
      const ch = body.slice(6).trim();
      if (!ch) return;
      const target = ch.startsWith('#') || ch.startsWith('&') ? ch : '#' + ch;
      if (await sendCurrent('join', '', target)) switchChannel(target);
      return;
    }
    if (!body.includes('\n') && body.startsWith('/msg ')) {
      const m = body.match(/^\/msg\s+(\S+)\s+([\s\S]+)$/);
      const nick = m && m[1];
      const text = m && m[2] ? m[2].trim() : '';
      if (!nick || !text) {
        setTransientStatus('usage: /msg <nick> <message>');
        return;
      }
      if (nick.startsWith('#') || nick.startsWith('&')) {
        setTransientStatus('/msg is for nicks — /join #chan to join a channel.');
        return;
      }
      // open the conversation first, then send into it as a dm: the
      // outbox item carries the bare nick as its channel, and the
      // daemon privmsgs it with no further changes.
      openDm(nick);
      if (await sendCurrent('message', text, nick)) {
        const optimistic = { id: 'local-' + Date.now() + '-' + Math.random().toString(36).slice(2, 8), ts: Date.now(), channel: nick, text, kind: 'message' };
        pending.push(optimistic);
        renderPending(optimistic);
      }
      return;
    }
    if (!body.includes('\n') && /^\/part(?:\s+(.+))?$/.test(body)) {
      const arg = (body.match(/^\/part(?:\s+(.+))?$/) || [])[1];
      const target = arg ? arg.trim() : current;
      if (!target) return;
      // in a privmsg, /part closes the conversation — there is no irc
      // part for a query. with an argument, the target decides: a
      // channel is parted, a nick is closed.
      if (isDm(target)) await closeConversation(target);
      else await partChannel(target);
      return;
    }
    // any other single-line slash command (/np, /np true, /foo):
    // still sent to the outbox exactly as before — the daemon
    // consumes the ones it knows — but rendered locally as a command
    // echo (» /np), never as a "you: /np" chat row. /me stays an
    // action, as before.
    if (!body.includes('\n') && body.startsWith('/') && !body.startsWith('/me ')) {
      if (await sendCurrent('message', body)) renderCommandEcho(body);
      return;
    }
    // plain message: text goes out after the files — image first,
    // then text.
    let kind = 'message';
    let text = raw;
    if (body.startsWith('/me ')) { kind = 'action'; text = body.slice(4); }
    const lines = text.split('\n').map((l) => l.trim()).filter(Boolean);
    if (lines.length && await sendCurrent(kind, text, channel)) {
      for (const line of lines) {
        const optimistic = { id: 'local-' + Date.now() + '-' + Math.random().toString(36).slice(2, 8), ts: Date.now(), channel, text: line, kind };
        pending.push(optimistic);
        renderPending(optimistic);
      }
    }
  } finally {
    sendBusy = false; updateSendState();
  }
});

// -------------------------------------------------------- file upload ---
// pick (📎), drop, or paste stages an image, audio, video, text or
// json file on the composer with a preview — nothing sends until send
// is hit. then, per file: GET /api/bouncer/upload-token -> POST the
// file to the up-service as multipart {file, token, describe?} -> on
// success uploadFile returns the message text ("<url> —
// <description>" for images when the describe toggle is on, just the
// url otherwise; descriptions are opt-in, off by default — the
// up-service only describes when describe=1, and never for audio,
// video, text or json). the caller sends it, so the text and the
// files land together instead of the text racing ahead of a
// still-describing image. the sent url linkifies via linkifyText, same
// as any pasted link. onPhase reports the phase for the log row
// ("describing" once the describe starts). on any failure the status
// line says so in plain text, uploadFile returns null, and the file
// stays staged, so send can be hit again to retry it. the send api
// and the daemon are untouched. the up-service lives at
// up.casuconsulto.click (no port — caddy holds 443 since dec 9); the
// status line doubles as the upload progress line while an upload is
// running.

function setUploadStatus(text) {
  pushStatus.hidden = false;
  pushStatus.textContent = text;
}

// a status message that reverts on its own: the push status line is
// shared with upload/paste messages, and a paste diagnostic shouldn't
// sit there forever in place of "push: on — this device". after a few
// seconds the push status comes back — unless an upload is running,
// in which case refreshPushUi skips and the upload's own completion
// restores it instead.
let statusTimer = null;
function setTransientStatus(text, ms = 8000) {
  setUploadStatus(text);
  if (statusTimer) clearTimeout(statusTimer);
  statusTimer = setTimeout(() => { statusTimer = null; refreshPushUi(); }, ms);
}

async function uploadFile(file, onPhase) {
  if (!current) { setUploadStatus('upload: pick a channel first.'); return null; }
  const isImage = file && file.type && file.type.startsWith('image/');
  if (!isImage && !isUploadable(file)) {
    setUploadStatus('upload: only images, audio, video, text and json — jpeg, png, webp, gif, heic, mp3, wav, ogg, m4a, mp4, webm, mov, txt, json.');
    return null;
  }
  if (uploadBusy) return null;
  uploadBusy = true;
  try {
    setUploadStatus('uploading…');
    const { res, data } = await api('/upload-token');
    if (res.status === 401) { showLogin(); return null; }
    if (!res.ok || !data || !data.ok || !data.token || !data.uploadUrl) {
      throw new Error((data && data.error) || ('token failed: ' + res.status));
    }
    const form = new FormData();
    form.append('file', file);
    form.append('token', data.token);
    // descriptions are opt-in (off by default): only ask for one when
    // the toggle is on and this file is an image. audio, video, text
    // and json never get described, so no describing state for them —
    // the upload goes straight to the return below.
    const wantDescribe = isImage && describeImages;
    if (wantDescribe) form.append('describe', '1');
    if (wantDescribe) { setUploadStatus('describing…'); if (onPhase) onPhase('describing'); }
    const upRes = await fetch(data.uploadUrl, { method: 'POST', body: form });
    let upData = null;
    try { upData = await upRes.json(); } catch { /* non-json body */ }
    if (!upRes.ok || !upData || !upData.ok || !upData.url) {
      const detail = upData && (upData.detail || upData.error);
      throw new Error(detail || ('upload failed: ' + upRes.status));
    }
    const text = (wantDescribe && upData.description) ? upData.url + ' — ' + upData.description : upData.url;
    // the status line goes back to push only once the upload is no
    // longer busy — refreshPushUi skips while uploadBusy is set.
    uploadBusy = false;
    await refreshPushUi();
    return text;
  } catch (e) {
    setUploadStatus('upload failed: ' + (e && e.message ? e.message : 'unknown error'));
    return null;
  } finally {
    uploadBusy = false;
  }
}

// staged attachments: pick / drop / paste stages files on the
// composer with a preview (messenger-style) and nothing leaves the
// device until send is hit — that way the wrong file never goes out
// by accident. × drops one before sending; switching channel or
// logging out drops them all.
function isUploadable(file) {
  if (!file) return false;
  const t = (file.type || '').toLowerCase();
  const name = file.name || '';
  // positively media, whatever the spelling — mime type, uti
  // (public.mpeg-4-audio), or the extension when the browser says
  // nothing useful.
  if (t.startsWith('image/') || t.startsWith('audio/') || t.startsWith('video/')) return true;
  if (t.includes('image') || t.includes('audio') || t.includes('video')) return true;
  if (t === 'text/plain' || t === 'application/json') return true;
  if (/\.(txt|json|mp3|wav|m4a|ogg|flac|opus|caf|aac|aiff|amr|wma|mp4|webm|mov|mkv)$/i.test(name)) return true;
  // no type at all: the browser can't say, so the up-service decides —
  // it sniffs content and 415s what it doesn't take, with the error
  // shown at send time. this was the dec 9 m4a failure: ios reports
  // no type for audio, and the old gate dropped the clip silently —
  // no server log, no error, nothing staged. a silent drop is worse
  // than a visible server rejection, so when in doubt, stage it.
  if (!t) return true;
  // a type the browser DOES report that isn't media or text is a real
  // no (pdf, zip, office docs...).
  return false;
}

function isVideoFile(file) {
  if (!file) return false;
  if (file.type && file.type.startsWith('video/')) return true;
  return !file.type && /\.(mp4|webm|mov|mkv)$/i.test(file.name || '');
}

function isAudioFile(file) {
  if (!file) return false;
  if (file.type && file.type.startsWith('audio/')) return true;
  if ((file.type || '').toLowerCase().includes('audio')) return true;
  return !file.type && /\.(mp3|wav|m4a|ogg|flac|opus|caf|aac|aiff|amr|wma)$/i.test(file.name || '');
}

// a rough waveform for staged audio: decode the file in an offline
// context and draw the peaks on a small canvas. preview only — the
// upload still sends the original file, and a file the browser can't
// decode (amr, wma) or that's too big to decode safely on a phone
// just keeps the ♪ chip. decode runs at stage time so the waveform
// is there by the time he looks; a failure is silent by design.
const WAVE_MAX_BYTES = 10 * 1024 * 1024;
const WAVE_PEAKS = 48;

async function computePeaks(file) {
  const ctx = new OfflineAudioContext(1, 1, 44100);
  const buf = await file.arrayBuffer();
  const audio = await ctx.decodeAudioData(buf);
  const data = audio.getChannelData(0);
  const peaks = [];
  const step = Math.max(1, Math.floor(data.length / WAVE_PEAKS));
  for (let i = 0; i < WAVE_PEAKS; i++) {
    let max = 0;
    const start = i * step;
    const end = Math.min(start + step, data.length);
    for (let j = start; j < end; j += Math.max(1, Math.floor(step / 32))) {
      const v = Math.abs(data[j]);
      if (v > max) max = v;
    }
    peaks.push(max);
  }
  return peaks;
}

function drawWave(canvas, peaks) {
  const dpr = window.devicePixelRatio || 1;
  const w = 160, h = 48;
  canvas.width = w * dpr;
  canvas.height = h * dpr;
  const ctx = canvas.getContext('2d');
  ctx.scale(dpr, dpr);
  const color = getComputedStyle(document.documentElement).getPropertyValue('--green').trim() || '#39ff6a';
  ctx.fillStyle = color;
  const bw = w / peaks.length;
  for (let i = 0; i < peaks.length; i++) {
    const bh = Math.max(2, peaks[i] * h);
    ctx.fillRect(i * bw + bw * 0.2, (h - bh) / 2, bw * 0.6, bh);
  }
}

function attachFiles(files) {
  let rejected = false;
  for (const file of files || []) {
    if (!isUploadable(file)) { rejected = true; continue; }
    const url = (file.type.startsWith('image/') || isVideoFile(file)) ? URL.createObjectURL(file) : null;
    const entry = { file, url, peaks: null };
    pendingFiles.push(entry);
    // audio gets a waveform if the browser can decode it in reasonable
    // memory — the entry is already staged, the peaks land when the
    // decode finishes and the preview re-renders.
    if (isAudioFile(file) && file.size <= WAVE_MAX_BYTES) {
      computePeaks(file).then((peaks) => {
        entry.peaks = peaks;
        renderPreview();
      }).catch(() => { /* keeps the ♪ chip */ });
    }
  }
  if (rejected) setUploadStatus('upload: only images, audio, video, text and json — jpeg, png, webp, gif, heic, mp3, wav, ogg, m4a, wma, mp4, webm, mov, txt, json.');
  renderPreview();
  msgInput.focus();
}

function removePending(entry) {
  const i = pendingFiles.indexOf(entry);
  if (i === -1) return;
  if (entry.url) URL.revokeObjectURL(entry.url);
  pendingFiles.splice(i, 1);
  renderPreview();
}

function clearPending() {
  for (const entry of pendingFiles) if (entry.url) URL.revokeObjectURL(entry.url);
  pendingFiles = [];
  renderPreview();
}

function renderPreview() {
  attachPreview.innerHTML = '';
  attachPreview.hidden = pendingFiles.length === 0;
  for (const entry of pendingFiles) {
    const item = document.createElement('div');
    item.className = 'preview-item';
    if (entry.url && isVideoFile(entry.file)) {
      const vid = document.createElement('video');
      vid.src = entry.url;
      vid.className = 'preview-video';
      vid.muted = true;
      vid.playsInline = true;
      vid.preload = 'metadata';
      item.appendChild(vid);
    } else if (entry.url) {
      const img = document.createElement('img');
      img.src = entry.url;
      img.alt = entry.file.name || 'image to send';
      item.appendChild(img);
    } else {
      const chip = document.createElement('span');
      chip.className = 'preview-file';
      const isAudio = isAudioFile(entry.file);
      chip.textContent = (isAudio ? '♪ ' : '') + (entry.file.name || (isAudio ? 'audio file' : 'text file'));
      // audio with decoded peaks gets a rough waveform above the
      // filename chip; without peaks (still decoding, undecodable
      // format, or over the decode cap) it's just the chip.
      if (isAudio && entry.peaks) {
        item.className = 'preview-item preview-item-audio';
        const wave = document.createElement('canvas');
        wave.className = 'preview-wave';
        item.appendChild(wave);
        drawWave(wave, entry.peaks);
      }
      item.appendChild(chip);
    }
    const x = document.createElement('button');
    x.type = 'button';
    x.className = 'preview-remove';
    x.setAttribute('aria-label', 'remove attachment');
    x.textContent = '×';
    x.addEventListener('click', () => removePending(entry));
    item.appendChild(x);
    attachPreview.appendChild(item);
  }
  updateSendState();
  // descriptions are opt-in and off by default: when an image is
  // staged, offer the toggle here — nowhere else, so the composer
  // stays clean. the choice persists in localStorage.
  if (pendingFiles.some((e) => e.file.type && e.file.type.startsWith('image/'))) {
    const label = document.createElement('label');
    label.className = 'describe-toggle';
    const box = document.createElement('input');
    box.type = 'checkbox';
    box.checked = describeImages;
    box.addEventListener('change', () => {
      describeImages = box.checked;
      try { localStorage.setItem('describeImages', describeImages ? '1' : '0'); } catch { /* no storage */ }
    });
    label.append(box, document.createTextNode(' describe images'));
    attachPreview.appendChild(label);
  }
}

// an upload in progress gets its own dimmed system row in the log —
// "uploading img_4829.jpg…" — then "describing…" while the up-service
// describes it. the row stays, like a command echo: the actual file
// message arrives below it as its own entry. that way a send with an
// image shows two entries, the progress and the thing itself, instead
// of the text going out alone while the image is still describing.
function renderUploadRow(file) {
  const row = document.createElement('div');
  row.className = 'msg sys';
  const ts = document.createElement('span');
  ts.className = 'ts';
  ts.textContent = fmtTime(Date.now());
  const body = document.createElement('span');
  body.className = 'body';
  body.textContent = 'uploading ' + (file.name || 'file') + '…';
  row.append(ts, body);
  logEl.appendChild(row);
  emptyState.hidden = true;
  logEl.scrollTop = logEl.scrollHeight;
  return body;
}

// several staged files go up one at a time, in order. returns the
// files that uploaded — {entry, text, body} each, in order — so the
// caller can send their messages before the text. uploadFile's
// uploadBusy guard only blocks a second upload started while one is
// in flight; these awaits are sequential, so each starts after the
// last finished. the composer cleans out the moment send is hit:
// staged files leave the input area here, and only come back if their
// upload or send fails — hit send again to retry, or × to drop. (not
// clearPending: that revokes the preview urls, and a failed file
// coming back needs its url alive.)
async function uploadPendingFiles() {
  if (!pendingFiles.length || !current) return [];
  const staged = [...pendingFiles];
  pendingFiles = [];
  renderPreview();
  const items = [];
  for (const entry of staged) {
    const body = renderUploadRow(entry.file);
    const text = await uploadFile(entry.file, (phase) => {
      if (phase === 'describing') body.textContent = 'describing ' + (entry.file.name || 'file') + '…';
    });
    if (text) items.push({ entry, text, body });
    else {
      body.textContent = 'upload failed: ' + (entry.file.name || 'file');
      pendingFiles.push(entry);
    }
  }
  renderPreview();
  return items;
}

// one /send per uploaded file, in order, with the same optimistic row
// the text path uses — the daemon echo replaces it by channel + text,
// as usual. a file that fails to send comes back into the input area,
// so send can be hit again to retry it; a file that sent has its
// preview url freed, the preview is already gone.
async function sendFileTexts(items, channel) {
  for (let i = 0; i < items.length; i++) {
    const { entry, text, body } = items[i];
    const { res, data } = await api('/send', {
      method: 'POST',
      headers: { 'Content-Type': 'application/json' },
      body: JSON.stringify({ channel, text, kind: 'message' }),
    });
    if (res.status === 401) {
      showLogin();
      for (let j = i; j < items.length; j++) pendingFiles.push(items[j].entry);
      renderPreview();
      return;
    }
    if (!res.ok || !data || !data.ok) {
      setUploadStatus('send failed: ' + (data && data.error ? data.error : res.status));
      body.textContent = 'send failed: ' + (entry.file.name || 'file');
      pendingFiles.push(entry);
      continue;
    }
    if (entry.url) URL.revokeObjectURL(entry.url);
    const optimistic = { id: 'local-' + Date.now() + '-' + Math.random().toString(36).slice(2, 8), ts: Date.now(), channel, text, kind: 'message' };
    pending.push(optimistic);
    renderPending(optimistic);
  }
  renderPreview();
}

attachBtn.addEventListener('click', () => fileInput.click());

fileInput.addEventListener('change', () => {
  const files = fileInput.files ? [...fileInput.files] : [];
  fileInput.value = '';
  if (files.length) attachFiles(files);
});

// drag and drop onto the log / composer, not just the picker: the
// drop target is the whole chat panel, so it works at phone width too
// (a phone files app can drag an image onto the page). the highlight
// is the only visual change; dropping anywhere else on the page does
// nothing, so a stray drop never navigates away.
chatPanel.addEventListener('dragenter', (e) => {
  e.preventDefault();
  chatPanel.classList.add('dragover');
});
chatPanel.addEventListener('dragover', (e) => {
  e.preventDefault();
  chatPanel.classList.add('dragover');
});
chatPanel.addEventListener('dragleave', (e) => {
  if (e.target === chatPanel || !chatPanel.contains(e.relatedTarget)) chatPanel.classList.remove('dragover');
});
chatPanel.addEventListener('drop', (e) => {
  e.preventDefault();
  chatPanel.classList.remove('dragover');
  const files = e.dataTransfer && e.dataTransfer.files ? [...e.dataTransfer.files] : [];
  if (files.length) attachFiles(files);
});

// paste: ctrl+v on desktop, paste from the clipboard on mobile —
// same event path either way (mobile browsers fire paste on the
// focused editable, i.e. the composer). read the clipboard items,
// take image, audio and video files, stage them on the composer,
// same as attach/drop — nothing sends until send is hit. a clipboard
// with no file in it is a plain text paste: do nothing and never
// preventDefault, so text still lands in the composer untouched. the
// listener is document-wide but only fires when the paste target is
// inside the chat panel, or the page body itself (clicking the log
// leaves focus on the body) — a paste into the join box or the
// passcode field is never touched.
//
// ios is flaky about what a file paste actually delivers, so the
// handler reads BOTH clipboardData.items and clipboardData.files
// (some versions populate files while items comes back empty), and a
// paste that clearly held a file but yielded nothing usable says so
// in the status line instead of silently doing nothing — that was the
// dec 9 m4a failure: paste an m4a, nothing stages, no error, no log.
// a file that arrives as a file:// link (a string, not the file) gets
// the same treatment: the page can't read a file:// url, so it says
// to use 📎 instead of pasting the useless link into the box.
document.addEventListener('paste', async (e) => {
  if (!authed || !current) return;
  const t = e.target;
  const inChat = t && (chatPanel.contains(t) || t === document.body || t === document.documentElement);
  if (!inChat) return;
  const cd = e.clipboardData;
  const items = (cd && cd.items) || [];
  let dtFiles = [];
  try { dtFiles = (cd && cd.files) || []; } catch { /* no files list */ }
  const files = [];
  const seen = new Set();
  let rejected = false;
  let nullFile = false;
  let fileUrl = false;
  let hasText = false;
  const addFile = (f) => {
    if (!f) return;
    if (!isUploadable(f)) { rejected = true; return; }
    const key = (f.name || '') + '|' + f.size + '|' + f.type;
    if (seen.has(key)) return;
    seen.add(key);
    files.push(f);
  };
  for (const item of items) {
    if (item.kind === 'file') {
      // getAsFile can throw on some browsers for some items — a throw
      // used to kill the whole handler silently, nothing staged, no
      // message. never let one item take the paste down with it.
      let f = null;
      try { f = item.getAsFile(); } catch { nullFile = true; }
      if (f) addFile(f);
      else nullFile = true;
    } else if (item.kind === 'string') {
      if ((item.type || '').includes('text')) hasText = true;
      if ((item.type || '').includes('file-url')) fileUrl = true;
    }
  }
  for (const f of dtFiles) addFile(f);
  if (files.length) {
    e.preventDefault();
    attachFiles(files);
    return;
  }
  // paste diagnostics are transient: they borrow the push status line
  // for a few seconds, then the push status comes back on its own.
  if (fileUrl) {
    e.preventDefault();
    setTransientStatus('paste: that came through as a file link, not the file — use 📎 to pick it instead.');
    return;
  }
  if (rejected) {
    setTransientStatus('upload: only images, audio, video, text and json — jpeg, png, webp, gif, heic, mp3, wav, ogg, m4a, wma, mp4, webm, mov, txt, json.');
    return;
  }
  // a clipboard that held only file-ish things and yielded nothing is
  // a failure worth naming; a plain text paste never reaches here.
  // and if the event fired but the clipboard came back completely
  // empty to the page, say that too — it means ios never handed the
  // file over at all, which is a different failure from a bad file.
  if (cd && !items.length && !dtFiles.length) {
    setTransientStatus('paste: nothing came through — the clipboard looks empty to the page. ios isn\'t handing the file over — use 📎 to pick it instead.');
  } else if ((nullFile || items.length) && !hasText) {
    setTransientStatus('paste: the file didn\'t come through — try 📎 instead.');
  }
});

usersToggle.addEventListener('click', () => {
  const collapsed = usersPanel.classList.toggle('collapsed');
  usersToggle.setAttribute('aria-expanded', String(!collapsed));
});

// --------------------------------------------------- right-click menu ---
// right-click a conversation in the left bar: part a channel, close a
// privmsg, or copy the name. one shared element, built fresh on every
// open from the row under the cursor — the same part/close functions
// the slash commands use, so the two can never drift apart. closes on
// a click anywhere else, on escape, or on a right-click elsewhere.

function closeCtxMenu() {
  ctxMenu.hidden = true;
  ctxMenu.innerHTML = '';
}

function ctxMenuItem(label, onClick) {
  const b = document.createElement('button');
  b.type = 'button';
  b.textContent = label;
  b.addEventListener('click', () => { closeCtxMenu(); onClick(); });
  return b;
}

function openCtxMenu(x, y, conv) {
  const dm = isDm(conv);
  ctxMenu.innerHTML = '';
  ctxMenu.appendChild(ctxMenuItem(dm ? 'close conversation' : 'part ' + conv, () => {
    if (dm) closeConversation(conv); else partChannel(conv);
  }));
  ctxMenu.appendChild(ctxMenuItem('copy name', async () => {
    try {
      await navigator.clipboard.writeText(conv);
    } catch {
      // the clipboard api needs a secure context + permission; the
      // textarea fallback works everywhere.
      const ta = document.createElement('textarea');
      ta.value = conv;
      document.body.appendChild(ta);
      ta.select();
      try { document.execCommand('copy'); } catch { /* nothing left to try */ }
      ta.remove();
    }
  }));
  ctxMenu.hidden = false;
  // keep it on screen: pull it back inside the viewport when the
  // cursor is near the right or bottom edge.
  const w = ctxMenu.offsetWidth, h = ctxMenu.offsetHeight;
  ctxMenu.style.left = Math.max(0, Math.min(x, window.innerWidth - w - 4)) + 'px';
  ctxMenu.style.top = Math.max(0, Math.min(y, window.innerHeight - h - 4)) + 'px';
}

channelList.addEventListener('contextmenu', (e) => {
  const li = e.target.closest('li');
  const conv = li && li.dataset.conv;
  if (!conv) return;
  e.preventDefault();
  e.stopPropagation();
  openCtxMenu(e.clientX, e.clientY, conv);
});

document.addEventListener('click', (e) => {
  if (!ctxMenu.hidden && !ctxMenu.contains(e.target)) closeCtxMenu();
});
document.addEventListener('keydown', (e) => {
  if (e.key === 'Escape') closeCtxMenu();
});
document.addEventListener('contextmenu', (e) => {
  if (!ctxMenu.hidden && !ctxMenu.contains(e.target)) closeCtxMenu();
});

joinForm.addEventListener('submit', async (e) => {
  e.preventDefault();
  const raw = joinInput.value.trim().replace(/^\/join\s+/, '');
  joinInput.value = '';
  if (!raw || !current) return;
  const target = raw.startsWith('#') || raw.startsWith('&') ? raw : '#' + raw;
  if (await sendCurrent('join', '', target)) switchChannel(target);
});

loginForm.addEventListener('submit', async (e) => {
  e.preventDefault();
  loginError.hidden = true;
  const { res, data } = await api('/auth', {
    method: 'POST',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ passcode: passcodeInput.value }),
  });
  passcodeInput.value = '';
  if (res.ok && data && data.ok) {
    current = null;
    bootstrap();
  } else {
    loginError.hidden = false;
    passcodeInput.focus();
  }
});

logoutBtn.addEventListener('click', async () => {
  await api('/auth', { method: 'DELETE' });
  showLogin();
});

// settings panel (⚙ in the header): font selector. toggles open/closed,
// closes on a click elsewhere or escape. the choice applies at once and
// persists — see applyFont above.
const settingsBtn = document.getElementById('settingsBtn');
const settingsPanel = document.getElementById('settingsPanel');
const fontSelect = document.getElementById('fontSelect');
if (settingsBtn && settingsPanel) {
  settingsBtn.addEventListener('click', (e) => {
    e.stopPropagation();
    settingsPanel.hidden = !settingsPanel.hidden;
  });
  document.addEventListener('click', (e) => {
    if (!settingsPanel.hidden && !settingsPanel.contains(e.target) && e.target !== settingsBtn) settingsPanel.hidden = true;
  });
  document.addEventListener('keydown', (e) => {
    if (e.key === 'Escape' && !settingsPanel.hidden) settingsPanel.hidden = true;
  });
}
if (fontSelect) fontSelect.addEventListener('change', () => applyFont(fontSelect.value));
const themeSelect = document.getElementById('themeSelect');
const paletteSelect = document.getElementById('paletteSelect');
if (themeSelect) themeSelect.addEventListener('change', () => applyTheme(themeSelect.value));
if (paletteSelect) paletteSelect.addEventListener('change', () => applyPalette(paletteSelect.value, true));
// read the stored font BEFORE applyTheme: picking a theme switches the
// font to its preferred font and persists it, which would overwrite a
// manual pick before it could be restored.
migrateScheme();
const savedFont = storedFont();
applyTheme(storedTheme());
if (savedFont !== null) applyFont(savedFont);

// a full page reload, for the home-screen web app, which has no
// browser chrome and therefore no refresh button of its own. a real
// reload, not a re-poll: it restarts the poll loop and re-fetches
// everything, which is the point when the page has gone stale.
refreshBtn.addEventListener('click', () => location.reload());

// ------------------------------------------------------------ web push ---
// web push (not the in-page Notification api — that one dies with the tab).
// the service worker lives at /hardchats/sw.js, scope /hardchats/; the
// server side is /api/bouncer/push/*, VAPID, subscriptions in the same kv.
// iphone: this only delivers in the background from the home-screen app
// (safari -> share -> add to home screen, ios 16.4+), never from a plain
// safari tab.

const pushSupported = ('serviceWorker' in navigator) && ('PushManager' in window);

let pushReg = null;
let pushInitDone = false;

if ('serviceWorker' in navigator) {
  // register on page load, login or not — the worker has to exist before
  // the app can subscribe, and registration is harmless unauthenticated.
  navigator.serviceWorker.register('/hardchats/sw.js').catch(() => { /* push just stays off */ });
}

function urlBase64ToUint8Array(base64String) {
  const padding = '='.repeat((4 - (base64String.length % 4)) % 4);
  const base64 = (base64String + padding).replace(/-/g, '+').replace(/_/g, '/');
  const raw = atob(base64);
  const out = new Uint8Array(raw.length);
  for (let i = 0; i < raw.length; i++) out[i] = raw.charCodeAt(i);
  return out;
}

async function refreshPushUi() {
  if (uploadBusy) return; // the status line belongs to the upload right now
  if (!pushSupported) {
    pushBtn.hidden = true;
    pushStatus.hidden = false;
    pushStatus.textContent = 'push: not supported in this browser';
    return;
  }
  pushStatus.hidden = false;
  try {
    pushReg = pushReg || await navigator.serviceWorker.getRegistration('/hardchats/');
    if (!pushReg) { pushBtn.hidden = true; pushStatus.textContent = 'push: reload once'; return; }
    const sub = await pushReg.pushManager.getSubscription();
    if (Notification.permission === 'denied') {
      pushBtn.hidden = false;
      pushBtn.disabled = true;
      pushBtn.textContent = 'notifications blocked';
      pushStatus.textContent = 'push: blocked';
      return;
    }
    pushBtn.disabled = false;
    if (sub) {
      pushBtn.hidden = false;
      pushBtn.textContent = 'notifications on ✓';
      pushStatus.textContent = 'push: on — this device';
    } else {
      pushBtn.hidden = false;
      pushBtn.textContent = 'enable notifications';
      pushStatus.textContent = 'push: off';
    }
  } catch {
    pushBtn.hidden = true;
    pushStatus.textContent = 'push: couldn’t check — reload';
  }
}

async function initPush() {
  if (pushInitDone) { refreshPushUi(); return; }
  pushInitDone = true;
  await refreshPushUi();
}

pushBtn.addEventListener('click', async () => {
  if (!pushSupported || pushBtn.disabled) return;
  pushBtn.disabled = true;
  try {
    pushReg = pushReg || await navigator.serviceWorker.getRegistration('/hardchats/');
    if (!pushReg) throw new Error('no service worker registration');
    const existing = await pushReg.pushManager.getSubscription();
    if (existing) {
      // turn off: unsubscribe locally, then remove the server copy.
      const endpoint = existing.endpoint;
      await existing.unsubscribe();
      await api('/push/unsubscribe', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify({ endpoint }),
      });
    } else {
      const perm = await Notification.requestPermission();
      if (perm !== 'granted') { await refreshPushUi(); return; }
      const { res, data } = await api('/push/config');
      if (!res.ok || !data || !data.vapidPublicKey) throw new Error('push not configured on the server');
      const sub = await pushReg.pushManager.subscribe({
        userVisibleOnly: true,
        applicationServerKey: urlBase64ToUint8Array(data.vapidPublicKey),
      });
      const saved = await api('/push/subscribe', {
        method: 'POST',
        headers: { 'Content-Type': 'application/json' },
        body: JSON.stringify(sub.toJSON()),
      });
      if (!saved.res.ok) {
        await sub.unsubscribe();
        throw new Error('server rejected the subscription');
      }
    }
  } catch (e) {
    pushStatus.hidden = false;
    pushStatus.textContent = 'push: couldn’t change the subscription (' + (e && e.message ? e.message : 'unknown error') + ').';
  } finally {
    pushBtn.disabled = false;
    await refreshPushUi();
  }
});


document.addEventListener('visibilitychange', () => {
  // the service worker logs each received push to indexeddb; re-read it
  // when the tab comes back so the status line stays honest.
  if (!document.hidden && authed) refreshPushUi();
});

bootstrap();
