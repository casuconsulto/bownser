// ansi art + irc formatting, api half (dec 12, 2026).
//
// covers: _lib cleanText (formatting codes preserved, other
// controls stripped, leading spaces kept, visible-char cap with a
// raw backstop), stripIrcFormatting (the digit leak: color digits
// never survive as text), normalizeEvent art fields (is_art /
// burst_count / art_lines validated and bounded, a bad block never
// rejects the summary), push payload bodies (plain text only), and
// the archive proxy passing art fields through verbatim.
//
// usage: node tests/test-ansi-api.js   (exit 0 = all pass)
// plain node, no jsdom: the api modules are requireable as-is.
const path = require('path');

const HC = path.join(__dirname, '..');
process.env.BOUNCER_UI_SECRET = 'test-secret';
const lib = require(path.join(HC, '..', 'api', 'bouncer', '_lib'));
const push = require(path.join(HC, '..', 'api', 'bouncer', '_push'));
const archiveHandler = require(path.join(HC, '..', 'api', 'bouncer', '_archive'));

const results = [];
function check(name, ok, extra) {
  results.push([ok ? 'PASS' : 'FAIL', name, extra || '']);
}
const eq = (a, b) => JSON.stringify(a) === JSON.stringify(b);

// --- cleanText ---------------------------------------------------------
check('cleanText: plain text unchanged', lib.cleanText('hello world') === 'hello world');
check('cleanText: trailing whitespace trimmed, leading kept',
  lib.cleanText('   indented   ') === '   indented');
check('cleanText: empty / whitespace-only / non-string -> null',
  lib.cleanText('') === null && lib.cleanText('   ') === null &&
  lib.cleanText(null) === null && lib.cleanText(42) === null);
check('cleanText: every irc formatting code preserved',
  lib.cleanText('\x02b\x03c\x0fr\x11m\x16v\x1di\x1es\x1fu') ===
    '\x02b\x03c\x0fr\x11m\x16v\x1di\x1es\x1fu');
check('cleanText: color codes keep their digits',
  lib.cleanText('\x0304,12red on blue\x0f plain') === '\x0304,12red on blue\x0f plain');
check('cleanText: non-irc controls stripped (bell, nul, esc, del, cr/lf)',
  lib.cleanText('a\x07b\x00c\x1b[31md\x7fe\r\nf') === 'abc[31mdef',
  JSON.stringify(lib.cleanText('a\x07b\x00c\x1b[31md\x7fe\r\nf')));
check('cleanText: tab kept (alignment)', lib.cleanText('a\tb') === 'a\tb');
check('cleanText: formatting-only body is empty',
  lib.cleanText('\x02\x0304,12\x0f') === null);
check('cleanText: 500 visible chars ok, 501 rejected',
  lib.cleanText('x'.repeat(500)) !== null && lib.cleanText('x'.repeat(501)) === null);
check('cleanText: colored text may exceed 500 raw chars',
  lib.cleanText(('\x0304x').repeat(500)) !== null,
  'raw len ' + ('\x0304x').repeat(500).length);
check('cleanText: raw backstop caps code flooding',
  lib.cleanText('\x02'.repeat(lib.MAX_TEXT_RAW) + 'x') === null);
check('cleanText: leading spaces count toward the visible cap',
  lib.cleanText(' '.repeat(499) + 'x') !== null &&
  lib.cleanText(' '.repeat(500) + 'x') === null);

// --- stripIrcFormatting -------------------------------------------------
check('strip: fg,bg digits go with the code (digit leak)',
  lib.stripIrcFormatting('\x0304,12hello') === 'hello');
check('strip: one-digit fg', lib.stripIrcFormatting('\x034hello') === 'hello');
check('strip: two-digit fg then text digit survives',
  lib.stripIrcFormatting('\x03456') === '6');
check('strip: bare color code eats nothing after it',
  lib.stripIrcFormatting('\x03hello') === 'hello' &&
  lib.stripIrcFormatting('a\x03,b') === 'a,b');
check('strip: fg without bg digits leaves the comma as text',
  lib.stripIrcFormatting('\x034,hello') === ',hello');
check('strip: bold/italic/underline/strike/reverse/mono/reset gone',
  lib.stripIrcFormatting('\x02b\x1di\x1fu\x1es\x16v\x11m\x0f!') === 'biusvm!');
check('strip: non-string -> empty', lib.stripIrcFormatting(null) === '');

// --- normalizeEvent: art fields -----------------------------------------
const base = { channel: '#tcpdirect', nick: 'bob', type: 'message' };
let m = lib.normalizeEvent({ ...base, text: 'ansi art (3 lines)' });
check('event: no art fields -> none stored',
  m !== null && !('art_lines' in m) && !('is_art' in m) && !('burst_count' in m));

const artLines = ['\x0304,01  ▄▄▄', '', '   \x02bold\x0f tail  '];
m = lib.normalizeEvent({ ...base, text: 'ansi art (3 lines)', is_art: true, burst_count: 3, art_lines: artLines });
check('event: art block stored verbatim (codes, leading spaces, blank line)',
  m !== null && eq(m.art_lines, artLines) && m.is_art === true && m.burst_count === 3,
  JSON.stringify(m && m.art_lines));

m = lib.normalizeEvent({ ...base, text: 'summary', art_lines: ['x'] });
check('event: is_art derived from a usable block', m.is_art === true);
m = lib.normalizeEvent({ ...base, text: 'summary', is_art: false, art_lines: ['x'] });
check('event: explicit is_art false kept, block still stored',
  m.is_art === false && eq(m.art_lines, ['x']));
m = lib.normalizeEvent({ ...base, text: 'summary', is_art: 'yes', burst_count: 'lots' });
check('event: non-bool is_art / non-numeric burst_count dropped, event kept',
  m !== null && !('is_art' in m) && !('burst_count' in m));
m = lib.normalizeEvent({ ...base, text: 'summary', burst_count: 999999 });
check('event: burst_count clamped to bound', m.burst_count === lib.MAX_BURST_COUNT);
m = lib.normalizeEvent({ ...base, text: 'summary', burst_count: 12.9 });
check('event: burst_count floored to int', m.burst_count === 12);
m = lib.normalizeEvent({ ...base, text: 'summary', burst_count: -4 });
check('event: negative burst_count dropped', !('burst_count' in m));

m = lib.normalizeEvent({ ...base, text: 'summary', art_lines: 'not an array' });
check('event: invalid art_lines dropped, summary still accepted',
  m !== null && !('art_lines' in m) && m.text === 'summary');
m = lib.normalizeEvent({ ...base, text: 'summary', art_lines: [42, null, 'ok', { x: 1 }] });
check('event: non-string art lines dropped, strings kept',
  eq(m.art_lines, ['ok']));
m = lib.normalizeEvent({ ...base, text: 'summary', art_lines: [] });
check('event: empty art_lines stored as nothing', !('art_lines' in m));

m = lib.normalizeEvent({
  ...base, text: 'summary',
  art_lines: Array.from({ length: 150 }, (_, i) => 'line ' + i),
});
check('event: art_lines capped at 100 lines', m.art_lines.length === 100);
m = lib.normalizeEvent({ ...base, text: 'summary', art_lines: ['x'.repeat(900)] });
check('event: art line capped at 600 raw chars', m.art_lines[0].length === 600);
m = lib.normalizeEvent({
  ...base, text: 'summary',
  art_lines: Array.from({ length: 100 }, () => 'y'.repeat(600)),
});
const artTotal = m.art_lines.reduce((n, l) => n + l.length, 0);
check('event: art block capped at 32k total', artTotal <= lib.MAX_ART_TOTAL,
  'total ' + artTotal);
m = lib.normalizeEvent({ ...base, text: 'summary', art_lines: ['a\x07b\x0304c\r\nd'] });
check('event: art line strips non-irc controls, keeps color',
  eq(m.art_lines, ['ab\x0304cd']), JSON.stringify(m.art_lines));

m = lib.normalizeEvent({ ...base, text: '\x0304colored summary\x0f', art_lines: ['x'] });
check('event: colored summary text preserved', m.text === '\x0304colored summary\x0f');
m = lib.normalizeEvent({ channel: '#tcpdirect', nick: 'bob', type: 'join', text: '', art_lines: ['x'] });
check('event: system events carry no art fields',
  m !== null && m.text === 'joined' && !('art_lines' in m));

// --- push payload ---------------------------------------------------------
let p = push.pushPayload({ channel: '#tcpdirect', nick: 'bob', type: 'message', text: '\x0304,12hello\x02 world\x0f', id: '1', ts: 1 });
check('push: body stripped of codes and color digits', p.body === 'hello world', p.body);
p = push.pushPayload({ channel: '#tcpdirect', nick: 'bob', type: 'action', text: '\x1dwaves\x0f', id: '1', ts: 1 });
check('push: action body plain with the * nick form', p.body === '* bob waves', p.body);
p = push.pushPayload({ channel: '#tcpdirect', nick: 'bob', type: 'message', text: '\x0304\x0f', is_art: true, art_lines: ['x'], id: '1', ts: 1 });
check('push: formatting-only art body falls back to ansi art', p.body === 'ansi art');
p = push.pushPayload({ channel: '#tcpdirect', nick: 'bob', type: 'message', text: 'ansi art (42 lines)', is_art: true, burst_count: 42, art_lines: ['x'], id: '1', ts: 1 });
check('push: art summary text is the body', p.body === 'ansi art (42 lines)');

// --- archive proxy passthrough ---------------------------------------------
async function archiveTests() {
  const session = lib.signSession(Date.now() + 60 * 1000);
  const upstreamMsg = {
    id: 'a1', ts: 1765500000.5, channel: '#tcpdirect', nick: 'bob',
    text: 'ansi art (2 lines)', type: 'message', prefix: '', echo: false,
    is_art: true, burst_count: 2,
    art_lines: ['\x0304,01  ▄▄▄', ''],
  };
  const realFetch = global.fetch;
  process.env.ARCHIVE_API_BASE = 'https://box.example';
  process.env.ARCHIVE_API_TOKEN = 'sekrit-token';
  global.fetch = async () => ({
    ok: true, status: 200,
    json: async () => ({ ok: true, messages: [upstreamMsg], has_more: false }),
  });
  try {
    const res = {
      code: null, body: null, headers: {},
      setHeader(k, v) { this.headers[k] = v; },
      status(c) { this.code = c; return this; },
      json(o) { this.body = o; return this; },
    };
    await archiveHandler({
      method: 'GET',
      query: { mode: 'history', channel: '#tcpdirect' },
      headers: { cookie: 'bouncer_session=' + session },
      url: '/api/bouncer/archive',
    }, res);
    check('archive: art_lines/is_art/burst_count pass through verbatim',
      res.code === 200 && eq(res.body.messages[0], upstreamMsg),
      JSON.stringify(res.body && res.body.messages[0]));
  } finally {
    global.fetch = realFetch;
    delete process.env.ARCHIVE_API_BASE;
    delete process.env.ARCHIVE_API_TOKEN;
  }
}

(async () => {
  await archiveTests();
  let fail = 0;
  for (const [st, name, extra] of results) {
    if (st === 'FAIL') fail++;
    console.log(st + ' ' + name + (extra ? ' — ' + extra : ''));
  }
  console.log((results.length - fail) + '/' + results.length + ' passed');
  process.exit(fail ? 1 : 0);
})().catch((e) => { console.error(e); process.exit(1); });
