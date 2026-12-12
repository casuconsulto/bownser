// ansi art viewer + irc formatting ui tests (dec 12, 2026).
//
// covers: the formatting parser rendered in the live log (fg/bg,
// bold/italic/underline/strike/reverse/monospace/reset, bare \x03
// reset, xss text staying text, url linkify inside colored text),
// the art summary link (only with art_lines, mention tap not
// triggered), the viewer overlay (exact lines, colored spans,
// blank lines, fit floor, esc/backdrop/× close, focus in and
// back), and archive/search-shaped art messages opening the
// viewer through scrollback and search context.
//
// usage: node tests/test-ansi-viewer.js   (exit 0 = all pass)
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
check('viewer markup: overlay, dialog role, aria-modal, label, starts hidden',
  /<div id="artViewer" class="art-viewer" hidden>/.test(indexHtml) &&
  indexHtml.includes('role="dialog"') &&
  indexHtml.includes('aria-modal="true"') &&
  indexHtml.includes('aria-label="ansi art viewer"') &&
  indexHtml.includes('id="artViewerPre"') &&
  indexHtml.includes('id="artViewerClose"'));
check('no autocomplete="off" anywhere in index',
  !indexHtml.includes('autocomplete="off"'));
check('app.js: message bodies never reach innerHTML',
  !appJs.includes('body.innerHTML') && !appJs.includes('linkifyText'));
check('css: mirc palette vars 0-15 + fg/bg classes',
  [0, 1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15].every((n) =>
    styleCss.includes('--irc-' + n + ':') &&
    styleCss.includes('.irc-fg-' + n + ' ') &&
    styleCss.includes('.irc-bg-' + n + ' ')));
const viewerCss = styleCss.slice(styleCss.indexOf('.art-viewer {'),
  styleCss.indexOf('.empty {'));
check('css: viewer fixed overlay, black pre, pre-wrap off, 1.12 lines, 44px close',
  viewerCss.includes('position: fixed') &&
  viewerCss.includes('background: #000') &&
  viewerCss.includes('white-space: pre;') &&
  viewerCss.includes('line-height: 1.12') &&
  viewerCss.includes('width: 44px; height: 44px'));
check('css: art link is a >=44px tap target',
  /\.msg \.body a\.art-link \{[^}]*min-height: 44px/.test(styleCss));
const mobileCss = styleCss.slice(styleCss.indexOf('@media (max-width: 700px)'));
check('css: phone viewer nearly full-bleed',
  mobileCss.includes('.art-viewer { padding: 8px; }') &&
  mobileCss.includes('.art-viewer-panel { max-width: calc(100vw - 16px)'));
check('css: square-cornered themes square the viewer too',
  styleCss.includes('[data-theme="bbs"] .art-viewer-panel') &&
  styleCss.includes('[data-theme="terminal"] .art-viewer-panel') &&
  styleCss.includes('[data-theme="hub"] .art-viewer-panel'));

// --- ui ----------------------------------------------------------------
const NOW = Math.floor(Date.now() / 1000);
const ART_LINES = ['\x0304,01  ▄▄▄', '', '  \x02hi\x0f there'];
const ARCH_ART_LINES = ['x'.repeat(220), '\x0309wide\x0f'];
const SEARCH_ART_LINES = ['\x0305,08search art\x0f', '  tail'];
const kvMsgs = [
  { id: 'c1', ts: (NOW - 100) * 1000, type: 'message', channel: '#tcpdirect', nick: 'bob', direction: 'in', prefix: '',
    text: '\x0304,01red\x0f plain \x02bold\x02 \x1dital\x1d \x1fund\x1f \x1estrike\x1e \x16rev\x16 \x11mono\x11' },
  { id: 'c2', ts: (NOW - 99) * 1000, type: 'message', channel: '#tcpdirect', nick: 'bob', direction: 'in', prefix: '',
    text: '\x0304red\x03plain' },
  { id: 'c3', ts: (NOW - 98) * 1000, type: 'message', channel: '#tcpdirect', nick: 'eve', direction: 'in', prefix: '',
    text: '<img src=x onerror=alert(1)> \x0304<b>not bold</b>' },
  { id: 'c4', ts: (NOW - 97) * 1000, type: 'message', channel: '#tcpdirect', nick: 'bob', direction: 'in', prefix: '',
    text: '\x0311see https://example.com/a. end' },
  { id: 'a1', ts: (NOW - 96) * 1000, type: 'message', channel: '#tcpdirect', nick: 'bob', direction: 'in', prefix: '',
    text: 'ansi art (3 lines) — tap to view', is_art: true, burst_count: 3, art_lines: ART_LINES },
  { id: 'p1', ts: (NOW - 95) * 1000, type: 'message', channel: '#tcpdirect', nick: 'bob', direction: 'in', prefix: '',
    text: 'just text, no art' },
];

function makePage() {
  const dom = new JSDOM(indexHtml, {
    url: 'https://casuconsulto.click/hardchats/?channel=%23tcpdirect',
    runScripts: 'outside-only', pretendToBeVisual: true,
  });
  const w = dom.window;
  w.alert = () => {};
  w.matchMedia = () => ({ matches: false, addEventListener: () => {} });
  w.fetch = async (url) => {
    const u = String(url);
    const reply = (data) => ({ status: 200, ok: true, json: async () => data });
    if (u.includes('/archive?')) {
      const params = new URLSearchParams(u.split('?')[1]);
      if (params.get('mode') === 'search') {
        return reply({
          ok: true, has_more: false,
          results: [{
            id: 's1', ts: NOW - 5000, channel: '#other', nick: 'eve',
            text: '\x0304needle\x0f art summary', type: 'message', prefix: '', echo: false,
            is_art: true, burst_count: 2, art_lines: SEARCH_ART_LINES,
          }],
        });
      }
      if (params.get('channel') === '#other') {
        return reply({
          ok: true, has_more: false,
          messages: [{
            id: 's1', ts: NOW - 5000, channel: '#other', nick: 'eve',
            text: '\x0304needle\x0f art summary', type: 'message', prefix: '', echo: false,
            is_art: true, burst_count: 2, art_lines: SEARCH_ART_LINES,
          }],
        });
      }
      return reply({
        ok: true, has_more: false,
        messages: [{
          id: 'arch1', ts: NOW - 400, channel: '#tcpdirect', nick: 'amy',
          text: 'ansi art (2 lines) — tap to view', type: 'message', prefix: '', echo: false,
          is_art: true, burst_count: 2, art_lines: ARCH_ART_LINES,
        }],
      });
    }
    if (u.includes('/users')) return reply({ ok: true, users: [] });
    if (u.includes('/send')) return reply({ ok: true });
    const params = new URLSearchParams(u.split('?')[1] || '');
    const channel = params.get('channel');
    if (!channel) {
      return reply({ ok: true, channels: ['#other', '#tcpdirect'], messages: [], status: { state: 'online', nick: 'oz' } });
    }
    return reply({
      ok: true, channels: ['#other', '#tcpdirect'], channel,
      messages: params.get('after') || channel !== '#tcpdirect' ? [] : kvMsgs,
      status: { state: 'online', nick: 'oz' },
    });
  };
  w.eval(appJs);
  return w;
}

async function uiTests() {
  const w = makePage();
  await sleep(60);
  const doc = w.document;
  const log = doc.getElementById('log');
  const rows = [...log.querySelectorAll('.msg')];
  const bodyOf = (i) => rows[i].querySelector('.body');

  // parser in the live log
  const spans = [...bodyOf(0).querySelectorAll('span')];
  const byText = (t) => spans.find((s) => s.textContent === t);
  check('parser: fg+bg span, plain text between codes',
    byText('red') && byText('red').classList.contains('irc-fg-4') &&
    byText('red').classList.contains('irc-bg-1') &&
    bodyOf(0).textContent === 'red plain bold ital und strike rev mono',
    bodyOf(0).textContent);
  check('parser: bold/italic/underline/strike classes',
    byText('bold').classList.contains('irc-b') &&
    byText('ital').classList.contains('irc-i') &&
    byText('und').classList.contains('irc-u') &&
    byText('strike').classList.contains('irc-s'));
  check('parser: reverse swaps to default fg/bg classes, mono class',
    byText('rev').classList.contains('irc-fg-default-bg') &&
    byText('rev').classList.contains('irc-bg-default-fg') &&
    byText('mono').classList.contains('irc-mono'));
  check('parser: reset ends color (plain has no fg class anywhere)',
    ![...bodyOf(0).querySelectorAll('[class*="irc-fg-"]')]
      .some((s) => s.textContent.includes('plain')));
  const c2spans = [...bodyOf(1).querySelectorAll('span')];
  check('parser: bare \\x03 resets fg/bg, digits never leak',
    bodyOf(1).textContent === 'redplain' &&
    c2spans.length === 1 && c2spans[0].classList.contains('irc-fg-4'),
    bodyOf(1).textContent);
  check('parser: xss text stays text, no injected elements',
    bodyOf(2).querySelector('img') === null &&
    bodyOf(2).querySelector('b') === null &&
    bodyOf(2).textContent.includes('<img src=x onerror=alert(1)>') &&
    bodyOf(2).textContent.includes('<b>not bold</b>'));
  const urlLink = bodyOf(3).querySelector('a');
  check('parser: url linkified inside colored text, keeps fg, dot outside',
    urlLink !== null &&
    urlLink.href === 'https://example.com/a' &&
    urlLink.textContent === 'https://example.com/a' &&
    urlLink.classList.contains('irc-fg-11') &&
    urlLink.target === '_blank' &&
    bodyOf(3).textContent === 'see https://example.com/a. end',
    bodyOf(3).textContent);

  // summary link only with art_lines
  const artLinks = [...log.querySelectorAll('a.art-link')];
  check('summary: exactly the art row body is a link, plain row is not',
    artLinks.length === 1 &&
    artLinks[0].textContent === 'ansi art (3 lines) — tap to view' &&
    bodyOf(5).querySelector('a') === null);
  const link = artLinks[0];
  const viewer = doc.getElementById('artViewer');
  const pre = doc.getElementById('artViewerPre');
  const closeBtn = doc.getElementById('artViewerClose');
  const composer = doc.getElementById('msgInput');
  check('viewer: starts hidden', viewer.hidden);

  link.click();
  await sleep(10);
  check('viewer: opens with exact lines, blank line preserved',
    !viewer.hidden &&
    pre.textContent === '  ▄▄▄\n\n  hi there',
    JSON.stringify(pre.textContent));
  const preSpans = [...pre.querySelectorAll('span')];
  check('viewer: colored spans (fg/bg on the block, bold inside)',
    preSpans.some((s) => s.textContent === '  ▄▄▄' &&
      s.classList.contains('irc-fg-4') && s.classList.contains('irc-bg-1')) &&
    preSpans.some((s) => s.textContent === 'hi' && s.classList.contains('irc-b')));
  check('viewer: font size fitted, close focused',
    /px$/.test(pre.style.fontSize) && doc.activeElement === closeBtn,
    pre.style.fontSize);
  check('summary tap does not mention the author',
    composer.value === '', JSON.stringify(composer.value));

  doc.dispatchEvent(new w.KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
  check('viewer: esc closes, focus returns to the link',
    viewer.hidden && doc.activeElement === link);

  link.click();
  await sleep(10);
  viewer.click(); // backdrop: target is the overlay itself
  check('viewer: backdrop tap closes', viewer.hidden);

  link.click();
  await sleep(10);
  closeBtn.click();
  check('viewer: × closes, focus returns to the link',
    viewer.hidden && doc.activeElement === link);

  // archive scrollback art row opens the viewer; wide block hits the floor
  doc.getElementById('archiveBar').querySelector('.archive-btn').click();
  await sleep(30);
  const archLink = log.querySelector('.msg .body a.art-link');
  check('archive: scrollback art summary renders as link',
    archLink !== null && archLink.textContent.includes('ansi art (2 lines)'));
  archLink.click();
  await sleep(10);
  check('archive: viewer opens with the archive block, wide line at floor size',
    !viewer.hidden &&
    pre.textContent === 'x'.repeat(220) + '\nwide' &&
    parseFloat(pre.style.fontSize) === 8,
    pre.style.fontSize);
  closeBtn.click();

  // search: colored snippet, safe mark, tap through to context art link
  doc.getElementById('searchBtn').click();
  doc.getElementById('searchInput').value = 'needle';
  doc.getElementById('searchForm').dispatchEvent(
    new w.Event('submit', { bubbles: true, cancelable: true }));
  await sleep(30);
  const result = doc.querySelector('.search-result');
  const mark = result && result.querySelector('mark');
  check('search: snippet colored, match marked, no color digits leak',
    result !== null && mark !== null && mark.textContent === 'needle' &&
    mark.querySelector('span.irc-fg-4') !== null &&
    !result.textContent.includes('04') &&
    result.textContent.includes('art summary'),
    result && result.textContent);
  result.click();
  await sleep(40);
  const ctxLink = log.querySelector('a.art-link');
  check('search: context row for the art summary links to the viewer',
    doc.getElementById('chanLabel').textContent === '#other' &&
    ctxLink !== null && ctxLink.textContent.includes('needle art summary'),
    log.textContent.slice(0, 120));
  ctxLink.click();
  await sleep(10);
  check('search: viewer opens with the search-shaped block',
    !viewer.hidden && pre.textContent === 'search art\n  tail',
    JSON.stringify(pre.textContent));
  doc.dispatchEvent(new w.KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
  check('search: esc closes viewer after search flow', viewer.hidden);
  w.close();
}

(async () => {
  await uiTests();
  let fail = 0;
  for (const [st, name, extra] of results) {
    if (st === 'FAIL') fail++;
    console.log(st + ' ' + name + (extra ? ' — ' + extra : ''));
  }
  console.log((results.length - fail) + '/' + results.length + ' passed');
  process.exit(fail ? 1 : 0);
})().catch((e) => { console.error(e); process.exit(1); });
