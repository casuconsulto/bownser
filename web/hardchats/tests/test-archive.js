// archive scrollback + search tests for hardchats (dec 11, 2026).
//
// covers: the api proxy (api/bouncer/_archive.js — session auth,
// env-unset 503, param validation/clamping, bearer forwarding,
// upstream failure mapping, token never in the response) with fetch
// and env mocked, and the ui (scrollback prepend + dedupe against
// the kv window + cursor advance + beginning marker, scroll
// preservation, error/retry, unavailable degradation, search render
// with safe <mark> highlight, scope params, tap-to-context with
// channel switch + flash + back-to-live, esc dismissal) in jsdom
// against the real index.html + app.js with fetch stubbed at the
// api boundary.
//
// usage: node tests/test-archive.js   (exit 0 = all pass)
// jsdom resolves from this repo, ~/workspace/jsdom-test, or the
// themes repo, whichever is installed.
const fs = require('fs');
const path = require('path');

let JSDOM;
for (const candidate of ['jsdom',
    '/home/hatch/workspace/jsdom-test/node_modules/jsdom',
    '/home/hatch/workspace/themes/node_modules/jsdom']) {
  try { ({ JSDOM } = require(candidate)); break; } catch (e) { /* next */ }
}
if (!JSDOM) { console.error('jsdom not found'); process.exit(1); }

const HC = path.join(__dirname, '..');
const indexHtml = fs.readFileSync(path.join(HC, 'index.html'), 'utf8');
const styleCss = fs.readFileSync(path.join(HC, 'style.css'), 'utf8');
const appJs = fs.readFileSync(path.join(HC, 'app.js'), 'utf8');

const results = [];
function check(name, ok, extra) {
  results.push([ok ? 'PASS' : 'FAIL', name, extra || '']);
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// --- static: markup + css --------------------------------------------
check('search button + panel markup, panel starts hidden',
  indexHtml.includes('id="searchBtn"') &&
  /<div id="searchPanel" class="search-panel" hidden>/.test(indexHtml) &&
  indexHtml.includes('id="archiveBar"'));
check('no autocomplete="off" anywhere in index',
  !indexHtml.includes('autocomplete="off"'));
check('search input capped at the proxy q cap',
  /id="searchInput"[^>]*maxlength="200"/.test(indexHtml));
const archiveCss = styleCss.slice(styleCss.indexOf('.archive-bar {'),
  styleCss.indexOf('.composer {'));
check('css: archive bar button is a >=44px target, theme vars only',
  archiveCss.includes('min-height: 44px') &&
  archiveCss.includes('background: var(--pane2)') &&
  !/#[0-9a-f]{3,8}\b/i.test(archiveCss));
const searchCss = styleCss.slice(styleCss.indexOf('.search-panel {'),
  styleCss.indexOf('.join {'));
check('css: search panel overlays, results scroll, >=44px rows, theme vars',
  searchCss.includes('position: absolute') &&
  searchCss.includes('overflow-y: auto') &&
  searchCss.includes('min-height: 44px') &&
  searchCss.includes('background: var(--pane2)') &&
  !/#[0-9a-f]{3,8}\b/i.test(searchCss));
check('css: square-cornered themes square the search panel too',
  styleCss.includes('[data-theme="bbs"] .search-panel') &&
  styleCss.includes('[data-theme="terminal"] .search-panel') &&
  styleCss.includes('[data-theme="hub"] .search-panel'));
const mobileCss = styleCss.slice(styleCss.indexOf('@media (max-width: 700px)'));
check('css: phone search panel full-width, 16px input, header stays one line',
  mobileCss.includes('.search-panel { top: 96px') &&
  mobileCss.includes('.search-form input { font-size: 16px; }') &&
  mobileCss.includes('.top-right #settingsBtn, .top-right #searchBtn, .top-right .refresh'));

// --- api proxy ---------------------------------------------------------
process.env.BOUNCER_UI_SECRET = 'test-secret';
const lib = require(path.join(HC, '..', 'api', 'bouncer', '_lib'));
const archiveHandler = require(path.join(HC, '..', 'api', 'bouncer', '_archive'));
const session = lib.signSession(Date.now() + 60 * 1000);

function fakeReq(query, opts) {
  opts = opts || {};
  return {
    method: opts.method || 'GET',
    query,
    headers: Object.assign(
      opts.noAuth ? {} : { cookie: 'bouncer_session=' + session },
      opts.headers || {}),
    url: '/api/bouncer/archive',
  };
}
function fakeRes() {
  return {
    code: null, body: null, headers: {},
    setHeader(k, v) { this.headers[k] = v; },
    status(c) { this.code = c; return this; },
    json(o) { this.body = o; return this; },
  };
}

async function proxyTests() {
  const calls = [];
  let upstream = async () => ({ ok: true, status: 200, json: async () => ({ ok: true, messages: [], has_more: false }) });
  const realFetch = global.fetch;
  global.fetch = async (url, opts) => { calls.push({ url, opts }); return upstream(url, opts); };
  try {
    // env unset: graceful 503, upstream never touched
    delete process.env.ARCHIVE_API_BASE;
    delete process.env.ARCHIVE_API_TOKEN;
    let res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: '#tcpdirect' }), res);
    check('proxy: env unset -> 503 archive not configured',
      res.code === 503 && res.body.ok === false && res.body.error === 'archive not configured' && calls.length === 0,
      JSON.stringify(res.body));

    process.env.ARCHIVE_API_BASE = 'https://box.example/archive-root/';
    process.env.ARCHIVE_API_TOKEN = 'sekrit-token';

    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: '#tcpdirect' }, { noAuth: true }), res);
    check('proxy: no ui session -> 401, upstream untouched',
      res.code === 401 && calls.length === 0);

    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: '#tcpdirect' }, { method: 'POST' }), res);
    check('proxy: non-get -> 405', res.code === 405);

    for (const [name, q] of [
      ['bad mode', { mode: 'nope', channel: '#x' }],
      ['history without channel', { mode: 'history' }],
      ['invalid channel', { mode: 'history', channel: 'bad chan!' }],
      ['search without q', { mode: 'search' }],
      ['search blank q', { mode: 'search', q: '   ' }],
      ['garbage before_ts', { mode: 'history', channel: '#x', before_ts: 'soon' }],
      ['negative before_ts', { mode: 'history', channel: '#x', before_ts: '-5' }],
    ]) {
      res = fakeRes();
      await archiveHandler(fakeReq(q), res);
      check('proxy: ' + name + ' -> 400', res.code === 400 && res.body.ok === false, JSON.stringify(res.body));
    }
    check('proxy: validation failures never reach upstream', calls.length === 0);

    // happy path + clamps
    calls.length = 0;
    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: '#tcpdirect', limit: '9999', before_ts: '1765500000.5' }), res);
    let u = new URL(calls[0].url);
    check('proxy: history forwards to {base}/archive/history, limit clamped to 200',
      res.code === 200 && u.origin + u.pathname === 'https://box.example/archive-root/archive/history' &&
      u.searchParams.get('limit') === '200' && u.searchParams.get('channel') === '#tcpdirect' &&
      u.searchParams.get('before_ts') === '1765500000.5', calls[0].url);
    check('proxy: bearer token sent server-side, absent from response',
      calls[0].opts.headers.Authorization === 'Bearer sekrit-token' &&
      !JSON.stringify(res.body).includes('sekrit-token'));

    calls.length = 0;
    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'search', q: 'x'.repeat(300), limit: '9999' }), res);
    u = new URL(calls[0].url);
    check('proxy: search limit clamped to 100, q capped at 200, no channel = all',
      u.pathname.endsWith('/archive/search') && u.searchParams.get('limit') === '100' &&
      u.searchParams.get('q').length === 200 && !u.searchParams.has('channel'));

    calls.length = 0;
    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: 'someNick', before_ts: '1765500000000' }), res);
    u = new URL(calls[0].url);
    check('proxy: dm conversation passes through, ms before_ts scaled to sec',
      u.searchParams.get('channel') === 'someNick' && u.searchParams.get('before_ts') === '1765500000');

    // upstream failure mapping: fixed strings, no body leak
    upstream = async () => ({ ok: false, status: 500, json: async () => ({ ok: false, error: 'db exploded sekrit-token' }) });
    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: '#x' }), res);
    check('proxy: upstream 500 -> 502 fixed error, nothing leaked',
      res.code === 502 && res.body.error === 'archive unavailable' &&
      !JSON.stringify(res.body).includes('sekrit'));

    upstream = async () => ({ ok: true, status: 200, json: async () => ({ ok: false, error: 'nope' }) });
    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: '#x' }), res);
    check('proxy: upstream ok:false -> 502', res.code === 502);

    upstream = async () => { const e = new Error('aborted'); e.name = 'AbortError'; throw e; };
    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: '#x' }), res);
    check('proxy: upstream timeout -> 504', res.code === 504 && res.body.error === 'archive unavailable');

    upstream = async () => { throw new Error('connect ECONNREFUSED box.example'); };
    res = fakeRes();
    await archiveHandler(fakeReq({ mode: 'history', channel: '#x' }), res);
    check('proxy: upstream unreachable -> 502, no url in error',
      res.code === 502 && !JSON.stringify(res.body).includes('box.example'));
  } finally {
    global.fetch = realFetch;
    delete process.env.ARCHIVE_API_BASE;
    delete process.env.ARCHIVE_API_TOKEN;
  }
}

// --- ui ----------------------------------------------------------------
const NOW = Math.floor(Date.now() / 1000);
const kvMsgs = [
  { id: 'k1', ts: (NOW - 100) * 1000, type: 'message', channel: '#tcpdirect', nick: 'bob', text: 'kv one', direction: 'in', prefix: '' },
  { id: 'k2', ts: (NOW - 90) * 1000, type: 'message', channel: '#tcpdirect', nick: 'bob', text: 'kv two', direction: 'in', prefix: '@' },
];

// archive stub: page 1 overlaps the kv window (a2 is k1 under another
// id), page 2 ends the archive. search finds a needle in #other.
function archiveReply(params, state) {
  if (state.mode === 'unavailable') {
    return { status: 503, ok: false, json: async () => ({ ok: false, error: 'archive not configured' }) };
  }
  if (state.mode === 'flaky' && !state.flaked) {
    state.flaked = true;
    return { status: 502, ok: false, json: async () => ({ ok: false, error: 'archive unavailable' }) };
  }
  const reply = (data) => ({ status: 200, ok: true, json: async () => data });
  if (params.get('mode') === 'search') {
    state.searchParams.push(params);
    return reply({
      ok: true, has_more: false,
      results: [{
        id: 's1', ts: NOW - 5000, channel: '#other', nick: 'eve',
        text: '<img src=x onerror=alert(1)> needle in a haystack',
        type: 'message', prefix: '', echo: false,
      }],
    });
  }
  const channel = params.get('channel');
  const before = Number(params.get('before_ts'));
  state.historyParams.push(params);
  if (channel === '#other') {
    // context around the search result (before = result ts + 1)
    return reply({
      ok: true, has_more: true,
      messages: [
        { id: 'c0', ts: NOW - 5010, channel: '#other', nick: 'eve', text: 'before the needle', type: 'message', prefix: '', echo: false },
        { id: 's1', ts: NOW - 5000, channel: '#other', nick: 'eve', text: '<img src=x onerror=alert(1)> needle in a haystack', type: 'message', prefix: '', echo: false },
      ],
    });
  }
  if (before > NOW - 300) {
    return reply({
      ok: true, has_more: true,
      messages: [
        { id: 'a1', ts: NOW - 300, channel: '#tcpdirect', nick: 'amy', text: 'old one', type: 'message', prefix: '', echo: false },
        { id: 'a2', ts: NOW - 100, channel: '#tcpdirect', nick: 'bob', text: 'kv one', type: 'message', prefix: '', echo: false },
      ],
    });
  }
  return reply({
    ok: true, has_more: false,
    messages: [
      { id: 'a0', ts: NOW - 400, channel: '#tcpdirect', nick: 'amy', text: 'oldest', type: 'message', prefix: '', echo: false },
      // system rows store raw: join "", part/quit reason only.
      // scrollback must synthesize display text like kv ingest.
      { id: 'sj', ts: NOW - 390, channel: '#tcpdirect', nick: 'hughmungus', text: '', type: 'join', prefix: '', echo: false },
      { id: 'sq', ts: NOW - 380, channel: '#tcpdirect', nick: 'hughmungus', text: 'Ping timeout: 4 minutes', type: 'quit', prefix: '', echo: false },
      { id: 'sp', ts: NOW - 370, channel: '#tcpdirect', nick: 'dwaan', text: 'bye', type: 'part', prefix: '', echo: false },
    ],
  });
}

function makePage(state) {
  const dom = new JSDOM(indexHtml, {
    url: 'https://casuconsulto.click/hardchats/?channel=%23tcpdirect',
    runScripts: 'outside-only', pretendToBeVisual: true,
  });
  const w = dom.window;
  w.alert = () => {};
  w.matchMedia = () => ({ matches: false, addEventListener: () => {} });
  w.fetch = async (url, opts) => {
    const u = String(url);
    const reply = (data) => ({ status: 200, ok: true, json: async () => data });
    if (u.includes('/archive?')) {
      return archiveReply(new URLSearchParams(u.split('?')[1]), state);
    }
    if (u.includes('/users')) return reply({ ok: true, users: [] });
    if (u.includes('/send')) return reply({ ok: true });
    const params = new URLSearchParams(u.split('?')[1] || '');
    const channel = params.get('channel');
    if (!channel) {
      return reply({ ok: true, channels: ['#other', '#tcpdirect'], messages: [], status: { state: 'online', nick: 'oz' } });
    }
    if (channel === '#other') {
      return reply({
        ok: true, channels: ['#other', '#tcpdirect'], channel,
        messages: [{ id: 'live1', ts: NOW * 1000, type: 'message', channel: '#other', nick: 'eve', text: 'live other', direction: 'in', prefix: '' }],
        status: { state: 'online', nick: 'oz' },
      });
    }
    return reply({
      ok: true, channels: ['#other', '#tcpdirect'], channel,
      messages: params.get('after') ? [] : kvMsgs,
      status: { state: 'online', nick: 'oz' },
    });
  };
  w.eval(appJs);
  return w;
}

async function uiTests() {
  // --- scrollback merge/dedupe/beginning + scroll preservation ---
  let state = { mode: 'ok', historyParams: [], searchParams: [] };
  let w = makePage(state);
  await sleep(60);
  let doc = w.document;
  const log = doc.getElementById('log');
  const bar = doc.getElementById('archiveBar');
  const rowTexts = () => [...log.querySelectorAll('.msg .body')].map((b) => b.textContent);
  check('ui: kv window renders, load-older bar present',
    JSON.stringify(rowTexts()) === JSON.stringify(['kv one', 'kv two']) &&
    bar.querySelector('.archive-btn') !== null, rowTexts().join('|'));

  // scroll preservation: height grows by 400 when the page lands
  Object.defineProperty(log, 'scrollHeight', {
    configurable: true,
    get() { return log.textContent.includes('old one') ? 1400 : 1000; },
  });
  log.scrollTop = 50;
  bar.querySelector('.archive-btn').click();
  await sleep(30);
  check('ui: scrollback prepends older, dedupes kv overlap by (ts,nick,text)',
    JSON.stringify(rowTexts()) === JSON.stringify(['old one', 'kv one', 'kv two']),
    rowTexts().join('|'));
  check('ui: prepend preserves scroll position (+height delta)',
    log.scrollTop === 450, 'scrollTop=' + log.scrollTop);
  check('ui: history asked before oldest rendered ts',
    Number(state.historyParams[0].get('before_ts')) === NOW - 100 &&
    state.historyParams[0].get('channel') === '#tcpdirect',
    state.historyParams[0].toString());

  bar.querySelector('.archive-btn').click();
  await sleep(30);
  check('ui: second page prepends, has_more=false -> beginning marker, no button',
    JSON.stringify(rowTexts()) === JSON.stringify(['oldest', 'joined', 'quit (Ping timeout: 4 minutes)', 'left (bye)', 'old one', 'kv one', 'kv two']) &&
    bar.textContent.includes('beginning of archive') &&
    bar.querySelector('.archive-btn') === null, bar.textContent);
  check('ui: cursor advanced to oldest fetched ts',
    Number(state.historyParams[1].get('before_ts')) === NOW - 300);
  w.close();

  // --- error + retry ---
  state = { mode: 'flaky', flaked: false, historyParams: [], searchParams: [] };
  w = makePage(state);
  await sleep(60);
  doc = w.document;
  const bar2 = doc.getElementById('archiveBar');
  bar2.querySelector('.archive-btn').click();
  await sleep(30);
  check('ui: failed load-older shows inline retry, log untouched',
    bar2.textContent.includes('retry') &&
    doc.getElementById('log').textContent.includes('kv one'));
  bar2.querySelector('.archive-btn').click();
  await sleep(30);
  check('ui: retry loads the page',
    doc.getElementById('log').textContent.includes('old one'));
  w.close();

  // --- unavailable degradation ---
  state = { mode: 'unavailable', historyParams: [], searchParams: [] };
  w = makePage(state);
  await sleep(60);
  doc = w.document;
  const bar3 = doc.getElementById('archiveBar');
  bar3.querySelector('.archive-btn').click();
  await sleep(30);
  check('ui: archive 503 -> unavailable line, chat unaffected',
    bar3.textContent.includes('archive unavailable') &&
    doc.getElementById('log').textContent.includes('kv two') &&
    bar3.querySelector('.archive-btn') === null);
  w.close();

  // --- search render + scope + tap-to-context + back to live ---
  state = { mode: 'ok', historyParams: [], searchParams: [] };
  w = makePage(state);
  await sleep(60);
  doc = w.document;
  const panel = doc.getElementById('searchPanel');
  doc.getElementById('searchBtn').click();
  check('ui: search button opens panel', !panel.hidden);
  doc.getElementById('searchInput').value = 'needle';
  doc.getElementById('searchForm').dispatchEvent(
    new w.Event('submit', { bubbles: true, cancelable: true }));
  await sleep(30);
  check('ui: default scope sends current channel',
    state.searchParams[0].get('channel') === '#tcpdirect' &&
    state.searchParams[0].get('q') === 'needle');
  const result = doc.querySelector('.search-result');
  check('ui: result renders channel/nick/time + marked match, no injected markup',
    result !== null &&
    result.textContent.includes('#other') &&
    result.textContent.includes('eve') &&
    result.querySelector('mark') !== null &&
    result.querySelector('mark').textContent === 'needle' &&
    result.querySelector('img') === null,
    result && result.textContent);

  doc.getElementById('scopeAll').click();
  doc.getElementById('searchForm').dispatchEvent(
    new w.Event('submit', { bubbles: true, cancelable: true }));
  await sleep(30);
  check('ui: all scope omits channel, aria-pressed tracks scope',
    !state.searchParams[1].has('channel') &&
    doc.getElementById('scopeAll').getAttribute('aria-pressed') === 'true' &&
    doc.getElementById('scopeCurrent').getAttribute('aria-pressed') === 'false');

  doc.querySelector('.search-result').click();
  await sleep(40);
  const log4 = doc.getElementById('log');
  const bar4 = doc.getElementById('archiveBar');
  check('ui: tap switches conversation and loads context around result',
    doc.getElementById('chanLabel').textContent === '#other' &&
    log4.textContent.includes('before the needle') &&
    log4.textContent.includes('needle in a haystack') &&
    panel.hidden,
    log4.textContent.slice(0, 120));
  check('ui: context fetch is history before result ts + 1s',
    state.historyParams.some((p) => p.get('channel') === '#other' &&
      Number(p.get('before_ts')) === NOW - 5000 + 1));
  const target = log4.querySelector('.msg.context-target');
  check('ui: result row highlighted in context',
    target !== null && target.textContent.includes('needle'));
  check('ui: back-to-live affordance in bar during context',
    bar4.querySelector('.archive-live') !== null);

  bar4.querySelector('.archive-live').click();
  await sleep(40);
  check('ui: back to live reloads kv window, context bar gone',
    log4.textContent.includes('live other') &&
    !log4.textContent.includes('before the needle') &&
    bar4.querySelector('.archive-live') === null,
    log4.textContent.slice(0, 120));

  // esc dismisses
  doc.getElementById('searchBtn').click();
  check('ui: panel reopens', !panel.hidden);
  doc.dispatchEvent(new w.KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
  check('ui: esc closes panel', panel.hidden);
  w.close();
}

(async () => {
  await proxyTests();
  await uiTests();
  let fail = 0;
  for (const [st, name, extra] of results) {
    if (st === 'FAIL') fail++;
    console.log(st + ' ' + name + (extra ? ' — ' + extra : ''));
  }
  console.log((results.length - fail) + '/' + results.length + ' passed');
  process.exit(fail ? 1 : 0);
})().catch((e) => { console.error(e); process.exit(1); });
