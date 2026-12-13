// slash-command autocomplete popup tests for hardchats (dec 11, 2026).
//
// covers: the command registry as rendered (contents, order, lowercase
// descriptions), prefix filtering, the token rules ("/" first char of
// the raw value only — a tapped mention in front never opens it; a
// space ends the token and closes it), tap-to-populate, keyboard
// navigation, the enter-intercept guard (enter completes while the
// popup is open, sends once args are typed), esc/outside dismissal,
// aria wiring, and the popup css (overlay, internal scroll, >=44px
// rows, theme vars only).
//
// the page under test is the real index.html + app.js in jsdom, with
// fetch stubbed at the api boundary so sends are recorded, not made.
// usage: node tests/test-slash-popup.js   (exit 0 = all pass)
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

// --- static: markup + aria -------------------------------------------
check('popup markup: listbox inside the input wrap, starts hidden',
  /<div id="slashPopup" class="slash-popup" role="listbox"[^>]*hidden><\/div>/.test(indexHtml));
check('composer is a combobox wired to the popup',
  indexHtml.includes('role="combobox"') &&
  indexHtml.includes('aria-haspopup="listbox"') &&
  indexHtml.includes('aria-expanded="false"') &&
  indexHtml.includes('aria-controls="slashPopup"') &&
  indexHtml.includes('aria-autocomplete="list"'));
check('no autocomplete="off" anywhere in index',
  !indexHtml.includes('autocomplete="off"'));

// --- static: css ------------------------------------------------------
const popupCss = styleCss.slice(styleCss.indexOf('.slash-popup {'),
  styleCss.indexOf('.attach-preview {'));
check('css: popup overlays above the input, never pushes layout',
  popupCss.includes('position: absolute') &&
  popupCss.includes('bottom: calc(100% + 6px)'));
check('css: capped height with internal scroll',
  popupCss.includes('max-height: min(46dvh, 340px)') &&
  popupCss.includes('overflow-y: auto'));
check('css: rows are >=44px tap targets',
  popupCss.includes('min-height: 44px'));
check('css: theme vars only (no hard-coded colors but the shadow)',
  popupCss.includes('background: var(--pane2)') &&
  popupCss.includes('border: 1px solid var(--line)') &&
  popupCss.includes('color: var(--green)') &&
  popupCss.includes('color: var(--muted)') &&
  !/#[0-9a-f]{3,8}\b/i.test(popupCss));
const mobileCss = styleCss.slice(styleCss.indexOf('@media (max-width: 700px)'));
check('css: phone rows grow to 48px, cap stays viewport-relative',
  mobileCss.includes('.slash-row { min-height: 48px') &&
  mobileCss.includes('.slash-popup { max-height: min(52dvh, 360px); }'));
check('css: square-cornered themes square the popup too',
  styleCss.includes('[data-theme="bbs"] .slash-popup') &&
  styleCss.includes('[data-theme="terminal"] .slash-popup') &&
  styleCss.includes('[data-theme="hub"] .slash-popup'));

// --- static: registry <-> send-handler pairing (drift guard) ---------
check('registry is one list in app.js with all six commands',
  appJs.includes('const SLASH_COMMANDS = [') &&
  ['ai', 'np', 'me', 'msg', 'join', 'part'].every((n) =>
    appJs.includes("{ name: '" + n + "',")));
check('send handler still branches on join/msg/part/me literals',
  appJs.includes("body.startsWith('/join ')") &&
  appJs.includes("body.startsWith('/msg ')") &&
  appJs.includes('/^\\/part(?:\\s+(.+))?$/') &&
  appJs.includes("body.startsWith('/me ')"));
check('ai/np ride the generic slash fallthrough (commented pairing)',
  appJs.includes('keep them in step') &&
  appJs.includes("body.startsWith('/') && !body.startsWith('/me ')"));

// --- harness ----------------------------------------------------------
const sends = [];
function makePage() {
  const dom = new JSDOM(indexHtml, {
    url: 'https://casuconsulto.click/hardchats/',
    runScripts: 'outside-only', pretendToBeVisual: true,
  });
  const w = dom.window;
  w.alert = () => {};
  w.matchMedia = () => ({ matches: false, addEventListener: () => {} });
  w.fetch = async (url, opts) => {
    const reply = (data) => ({ status: 200, ok: true, json: async () => data });
    if (String(url).includes('/send')) {
      sends.push(JSON.parse(opts.body));
      return reply({ ok: true });
    }
    if (String(url).includes('/users')) return reply({ ok: true, users: [] });
    return reply({ ok: true, channels: ['#tcpdirect'], messages: [],
                   status: { state: 'online', nick: 'oz' } });
  };
  w.eval(appJs);
  return w;
}

(async () => {
  const w = makePage();
  await sleep(50); // bootstrap: authed, #tcpdirect current
  const doc = w.document;
  const input = doc.getElementById('msgInput');
  const popup = doc.getElementById('slashPopup');
  const rows = () => [...popup.querySelectorAll('.slash-row')];
  const rowNames = () => rows().map((r) => r.id.replace('slash-opt-', ''));
  const type = (v) => {
    input.value = v;
    input.dispatchEvent(new w.Event('input', { bubbles: true }));
  };
  const key = (k, opts) => {
    const e = new w.KeyboardEvent('keydown',
      Object.assign({ key: k, bubbles: true, cancelable: true }, opts || {}));
    input.dispatchEvent(e);
    return e;
  };
  const tap = (el) => el.dispatchEvent(
    new w.Event('pointerdown', { bubbles: true, cancelable: true }));

  // --- registry as rendered ------------------------------------------
  type('/');
  check('"/" opens the popup with the full registry, in order',
    !popup.hidden &&
    JSON.stringify(rowNames()) ===
      JSON.stringify(['ai', 'np', 'me', 'msg', 'join', 'part']),
    rowNames().join(','));
  check('rows carry usage + one-line lowercase description',
    rows().every((r) => r.querySelector('.slash-usage') &&
      r.querySelector('.slash-desc') &&
      !/[A-Z]/.test(r.textContent)),
    rows().map((r) => r.textContent).join(' | '));
  check('rows are options, first highlighted, aria-expanded true',
    rows().every((r) => r.getAttribute('role') === 'option') &&
    rows()[0].getAttribute('aria-selected') === 'true' &&
    rows()[0].classList.contains('active') &&
    input.getAttribute('aria-expanded') === 'true' &&
    input.getAttribute('aria-activedescendant') === 'slash-opt-ai');

  // --- filtering + token rules ----------------------------------------
  type('/m');
  check('prefix filter: /m -> me, msg',
    JSON.stringify(rowNames()) === JSON.stringify(['me', 'msg']),
    rowNames().join(','));
  type('/ms');
  check('prefix filter: /ms -> msg only',
    JSON.stringify(rowNames()) === JSON.stringify(['msg']));
  type('/AI');
  check('filter is case-insensitive: /AI -> ai',
    JSON.stringify(rowNames()) === JSON.stringify(['ai']));
  type('/x');
  check('no match closes the popup',
    popup.hidden && input.getAttribute('aria-expanded') === 'false');
  type('bob: /m');
  check('tapped mention in front never opens it (raw first char rule)',
    popup.hidden);
  type(' /m');
  check('leading space never opens it', popup.hidden);
  type('/me waves');
  check('a space ends the token: popup closed in the argument phase',
    popup.hidden);
  type('hello');
  check('plain text never opens it', popup.hidden);

  // --- tap to populate --------------------------------------------------
  type('/');
  tap(rows()[4]); // /join
  check('tap populates "/join " (trailing space) and closes',
    input.value === '/join ' && popup.hidden, JSON.stringify(input.value));
  check('tap refocuses the composer with the caret at the end',
    doc.activeElement === input &&
    input.selectionStart === input.value.length);
  type('/n');
  tap(rows()[0]); // /np — no required argument
  check('no-arg commands still get the trailing space ("/np ")',
    input.value === '/np ' && popup.hidden, JSON.stringify(input.value));

  // --- keyboard navigation + enter intercept -----------------------------
  sends.length = 0;
  type('/');
  key('ArrowDown');
  check('arrow down highlights np',
    rows()[1].classList.contains('active') &&
    input.getAttribute('aria-activedescendant') === 'slash-opt-np');
  key('ArrowDown');
  key('ArrowUp');
  check('arrow up steps back to np', rows()[1].classList.contains('active'));
  key('ArrowUp');
  key('ArrowUp');
  check('arrow up wraps to part', rows()[5].classList.contains('active'));
  key('ArrowDown');
  check('arrow down wraps back to ai', rows()[0].classList.contains('active'));
  const enterEv = key('Enter');
  await sleep(20);
  check('enter while open completes "/ai ", never sends',
    enterEv.defaultPrevented && input.value === '/ai ' &&
    popup.hidden && sends.length === 0,
    JSON.stringify(input.value) + ' sends=' + sends.length);

  type('/np');
  key('Enter');
  await sleep(20);
  check('enter on an exact command completes first ("/np "), no send',
    input.value === '/np ' && sends.length === 0,
    JSON.stringify(input.value));
  key('Enter');
  await sleep(20);
  check('second enter sends /np through the generic fallthrough',
    sends.length === 1 && sends[0].text === '/np' &&
    sends[0].kind === 'message' && input.value === '',
    JSON.stringify(sends));

  type('/me waves');
  key('Enter');
  await sleep(20);
  check('enter with args typed sends immediately (action)',
    sends.length === 2 && sends[1].kind === 'action' &&
    sends[1].text === 'waves', JSON.stringify(sends[1]));

  sends.length = 0;
  type('/pa');
  const tabEv = key('Tab');
  await sleep(20);
  check('tab accepts the highlighted command, no send',
    tabEv.defaultPrevented && input.value === '/part ' &&
    sends.length === 0, JSON.stringify(input.value));

  type('/');
  key('Enter', { shiftKey: true });
  await sleep(20);
  check('shift+enter neither accepts nor sends while open',
    input.value === '/' && !popup.hidden && sends.length === 0);

  // --- dismissal ---------------------------------------------------------
  type('/m');
  key('Escape');
  check('esc dismisses', popup.hidden);
  type('/m'); // same value re-rendered
  check('esc stays dismissed at the same text', popup.hidden);
  type('/me');
  check('text change reopens after esc',
    !popup.hidden && JSON.stringify(rowNames()) === JSON.stringify(['me']));

  type('/j');
  check('popup open before outside tap', !popup.hidden);
  tap(doc.getElementById('log'));
  check('outside tap dismisses', popup.hidden);
  type('/jo');
  check('text change reopens after outside tap', !popup.hidden);

  w.close();
  let fail = 0;
  for (const [st, name, extra] of results) {
    if (st === 'FAIL') fail++;
    console.log(st + ' ' + name + (extra ? ' — ' + extra : ''));
  }
  console.log((results.length - fail) + '/' + results.length + ' passed');
  process.exit(fail ? 1 : 0);
})().catch((e) => { console.error(e); process.exit(1); });
