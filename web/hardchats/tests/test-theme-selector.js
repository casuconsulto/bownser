// unified selector adoption tests for hardchats (dec 11, 2026).
//
// covers: boot resolution from the casu-theme cookie (in-subset,
// outside-subset fallback + cookie preserved, unknown palette,
// locked font, font-follow), legacy paint + adoption shim (palette
// slug mapping, font-lock decision, unknown-version cookie blocks,
// cookie wins), mount config + palette counts, palette css coverage
// for every central slug of the offered themes, hub living-bg sync,
// selector-absent fallback, and no autocomplete="off" in index.
//
// the component under test is the real one, rendered from the themes
// repo (~/workspace/themes) the same way the endpoint generates it.
// usage: node tests/test-theme-selector.js   (exit 0 = all pass)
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
const THEMES = '/home/hatch/workspace/themes';
const indexHtml = fs.readFileSync(path.join(HC, 'index.html'), 'utf8');
const styleCss = fs.readFileSync(path.join(HC, 'style.css'), 'utf8');
const themesCss = fs.readFileSync(path.join(HC, 'themes.css'), 'utf8');
const appearanceJs = fs.readFileSync(path.join(HC, 'appearance.js'), 'utf8');
const appJs = fs.readFileSync(path.join(HC, 'app.js'), 'utf8');

const results = [];
function check(name, ok, extra) {
  results.push([ok ? 'PASS' : 'FAIL', name, extra || '']);
}
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

// --- static ---------------------------------------------------------
check('boot snippet in head, host hardchats, restricted to 4 themes',
  indexHtml.includes('data-host="hardchats"') &&
  indexHtml.includes('data-themes="phosphor,bbs,terminal,hub"') &&
  indexHtml.includes('data-default-theme="phosphor"'));
check('boot offers all 21 vendored fonts',
  /data-fonts="gohu,3270,bigblueterm,[^"]*terminess,system"/.test(indexHtml));
check('hosted selector css + js linked (v1 pinned)',
  indexHtml.includes('https://themes.casuconsulto.click/v1/selector.css') &&
  indexHtml.includes('https://themes.casuconsulto.click/v1/selector.js'));
check('settings has mount point, old selects gone',
  indexHtml.includes('id="theme-selector"') &&
  !indexHtml.includes('id="fontSelect"') &&
  !indexHtml.includes('id="themeSelect"') &&
  !indexHtml.includes('id="paletteSelect"'));
check('no autocomplete="off" anywhere in index',
  !indexHtml.includes('autocomplete="off"'));
check('note no longer claims no external loads',
  !indexHtml.includes('no external loads'));
check('canonical --theme-* aliases present for selector.css tint',
  styleCss.includes('--theme-background: var(--bg)') &&
  styleCss.includes('--theme-text: var(--text)') &&
  styleCss.includes('--theme-positive: var(--green)'));
check('settings panel phone-usable width + internal scroll',
  styleCss.includes('width: min(560px, calc(100vw - 32px))') &&
  styleCss.includes('overflow-y: auto'));
// phone layout (oz, dec 11 screenshot): whole app one viewport tall,
// composer reachable without page scroll, header controls (refresh
// included) on one shrunk line, placeholder is just "message…".
const mobileCss = styleCss.slice(styleCss.indexOf('@media (max-width: 700px)'));
check('phone: app clamped to viewport, no page scroll',
  mobileCss.includes('height: 100dvh') &&
  mobileCss.includes('overflow: hidden') &&
  !mobileCss.includes('height: auto'));
check('phone: header controls one nowrap line incl. refresh',
  mobileCss.includes('.top-right { flex-wrap: nowrap') &&
  mobileCss.includes('.top-right #settingsBtn, .top-right #searchBtn, .top-right .refresh'));
check('phone: log flexes (no min-height floor pushing composer out)',
  !styleCss.includes('min-height: 280px') &&
  !styleCss.includes('min-height: 300px') &&
  mobileCss.includes('.log { max-height: none; }'));
check('composer placeholder is plain, no instructions',
  indexHtml.includes('placeholder="message…"') &&
  !indexHtml.includes('/msg nick hi'));
check('app.js theme machinery removed',
  !appJs.includes('hardchatsFont') && !appJs.includes('applyTheme') &&
  !appJs.includes('fontSelect'));
// regression (dec 11 browser check): selector re-renders on theme-card
// click, detaching the target before the document click handler runs;
// contains(e.target) then closed the panel on every preview. the
// outside-click test must use composedPath.
check('settings outside-click uses composedPath (panel survives preview re-render)',
  appJs.includes('e.composedPath()') &&
  appJs.includes('path.includes(settingsPanel)') &&
  !appJs.includes('settingsPanel.contains(e.target)'));
check('appearance.js: shim + mount config',
  appearanceJs.includes('function adoptLegacy()') &&
  appearanceJs.includes("host: 'hardchats'") &&
  appearanceJs.includes("defaultTheme: THEME_DEFAULT") &&
  appearanceJs.includes("mode: 'both'"));

// every central palette slug of every offered theme has a real rule
const PALETTES = {
  phosphor: ['green', 'amber', 'white'],
  bbs: ['ansi', 'teal', 'magenta', 'mono', 'amber', 'green', 'white', 'c64'],
  terminal: ['afterglow', 'argonaut', 'atom', 'ayu-dark', 'ayu-light',
    'ayu-mirage', 'batman', 'catppuccin-frappe', 'catppuccin-latte',
    'catppuccin-macchiato', 'catppuccin-mocha', 'dracula',
    'everforest-dark', 'everforest-light', 'gruvbox-dark',
    'gruvbox-light', 'kanagawa', 'kanagawa-lotus', 'monokai',
    'night-owl', 'nord', 'one-dark', 'one-light', 'oxocarbon',
    'rose-pine', 'rose-pine-dawn', 'rose-pine-moon', 'solarized-dark',
    'solarized-light', 'tango-dark', 'tokyo-night', 'tomorrow-night',
    'tomorrow-night-bright', 'ubuntu'],
};
for (const [theme, pals] of Object.entries(PALETTES)) {
  const missing = pals.filter((p) => !themesCss.includes(
    ':root[data-theme="' + theme + '"][data-palette="' + p + '"]'));
  check(theme + ' palette css coverage (' + pals.length + ')',
    missing.length === 0, missing.join(','));
  check(theme + ' bare default rule',
    themesCss.includes(':root[data-theme="' + theme + '"] {'));
}
check('hub bare rule, no palettes',
  themesCss.includes(':root[data-theme="hub"] {') &&
  !themesCss.includes('[data-theme="hub"][data-palette='));

// --- harness ----------------------------------------------------------
function headScripts(html) {
  const head = html.slice(0, html.indexOf('</head>'));
  return [...head.matchAll(/<script([^>]*)>([\s\S]*?)<\/script>/g)]
    .map((m) => ({ attrs: m[1], body: m[2] }));
}
const scripts = headScripts(indexHtml);
const boot = scripts.find((s) => s.attrs.includes('data-host'));
const legacy = scripts.find((s) => s.body.includes('hardchatsTheme'));
check('boot + legacy scripts both in head', !!boot && !!legacy);

function cookieValue(state) {
  return 'casu-theme=' + encodeURIComponent(JSON.stringify(state)) +
    '; Domain=.casuconsulto.click; Path=/';
}
function readState(document) {
  const m = document.cookie.match(/casu-theme=([^;]+)/);
  return m ? JSON.parse(decodeURIComponent(m[1])) : null;
}
function makePage() {
  const dom = new JSDOM(indexHtml, {
    url: 'https://casuconsulto.click/hardchats/',
    runScripts: 'outside-only', pretendToBeVisual: true,
  });
  return dom.window;
}
const FONTS_CSV = 'gohu,3270,bigblueterm,daddytimemono,departuremono,' +
  'fantasquesansm,hack,heavydata,hurmit,iosevkatermslab,lekton,monofur,' +
  'monoid,mononoki,mplus,opendyslexic,profont,proggyclean,shuretechmono,' +
  'terminess,system';
function runBoot(window) {
  const fake = { dataset: {
    host: 'hardchats', defaultTheme: 'phosphor',
    themes: 'phosphor,bbs,terminal,hub', fonts: FONTS_CSV,
  } };
  Object.defineProperty(window.document, 'currentScript',
    { get: () => fake, configurable: true });
  window.eval(boot.body);
}

(async () => {
  // --- boot resolution ------------------------------------------------
  {
    const w = makePage();
    const state = { v: 1, theme: 'playa', random: false, palettes: {},
                    font: null, fontLock: false };
    w.document.cookie = cookieValue(state);
    runBoot(w);
    check('boot: playa cookie falls back to phosphor here',
      w.document.documentElement.dataset.theme === 'phosphor',
      w.document.documentElement.dataset.theme);
    check('boot: outside-subset cookie preserved untouched',
      JSON.stringify(readState(w.document)) === JSON.stringify(state));
  }
  {
    const w = makePage();
    w.document.cookie = cookieValue({ v: 1, theme: 'bbs', random: false,
      palettes: { bbs: 'c64' }, font: 'hack', fontLock: true });
    runBoot(w);
    const d = w.document.documentElement.dataset;
    check('boot: bbs/c64/locked hack paint pre-paint',
      d.theme === 'bbs' && d.palette === 'c64' && d.font === 'hack',
      JSON.stringify({ t: d.theme, p: d.palette, f: d.font }));
  }
  {
    const w = makePage();
    w.document.cookie = cookieValue({ v: 1, theme: 'terminal',
      random: false, palettes: { terminal: 'no-such-scheme' },
      font: null, fontLock: false });
    runBoot(w);
    const d = w.document.documentElement.dataset;
    check('boot: unknown palette falls back to solarized-dark',
      d.palette === 'solarized-dark', d.palette);
    check('boot: unlocked font follows theme (mononoki)',
      d.font === 'mononoki', d.font);
  }
  {
    const w = makePage();
    w.document.cookie = cookieValue({ v: 1, theme: 'hub', random: false,
      palettes: {}, font: null, fontLock: false });
    runBoot(w);
    const d = w.document.documentElement.dataset;
    check('boot: hub has no palette, font gohu',
      d.theme === 'hub' && d.palette === undefined && d.font === 'gohu',
      JSON.stringify({ t: d.theme, p: d.palette, f: d.font }));
  }

  // --- legacy paint + adoption shim -----------------------------------
  {
    const w = makePage();
    w.localStorage.setItem('hardchatsTheme', 'bbs');
    w.localStorage.setItem('hardchatsFont', 'hack'); // manual: != bigblueterm
    w.localStorage.setItem('hardchatsPalette', 'bbs-ice');
    runBoot(w);
    w.eval(legacy.body);
    const d = w.document.documentElement.dataset;
    check('legacy paint: bbs + ice-as-teal + hack, no cookie yet',
      d.theme === 'bbs' && d.palette === 'teal' && d.font === 'hack' &&
      readState(w.document) === null,
      JSON.stringify({ t: d.theme, p: d.palette, f: d.font }));
    w.eval(appearanceJs);
    const s = readState(w.document);
    check('shim adopts once: bbs, bbs-ice->teal, font locked',
      s && s.v === 1 && s.theme === 'bbs' && s.random === false &&
      s.palettes.bbs === 'teal' && s.font === 'hack' &&
      s.fontLock === true, JSON.stringify(s));
    w.localStorage.setItem('hardchatsTheme', 'terminal');
    w.eval(appearanceJs);
    check('shim never overwrites an existing cookie',
      readState(w.document).theme === 'bbs');
  }
  {
    const w = makePage();
    w.localStorage.setItem('hardchatsTheme', 'phosphor');
    w.localStorage.setItem('hardchatsFont', 'gohu'); // == preferred
    w.localStorage.setItem('hardchatsPalette', 'p3-amber');
    w.eval(appearanceJs);
    const s = readState(w.document);
    check('shim: p3-amber->amber, preferred font unlocked',
      s && s.theme === 'phosphor' && s.palettes.phosphor === 'amber' &&
      s.font === null && s.fontLock === false, JSON.stringify(s));
  }
  {
    const w = makePage();
    w.localStorage.setItem('hardchatsTheme', 'terminal');
    w.localStorage.setItem('hardchatsScheme', 'nord');
    w.eval(appearanceJs);
    const s = readState(w.document);
    check('shim: legacy scheme seeds terminal palette',
      s && s.theme === 'terminal' && s.palettes.terminal === 'nord',
      JSON.stringify(s));
  }
  {
    const w = makePage();
    // palette belongs to terminal even though current theme is bbs
    w.localStorage.setItem('hardchatsTheme', 'bbs');
    w.localStorage.setItem('hardchatsPalette', 'dracula');
    w.eval(appearanceJs);
    const s = readState(w.document);
    check('shim: palette transcribed under its owner theme',
      s && s.theme === 'bbs' && s.palettes.terminal === 'dracula' &&
      !s.palettes.bbs, JSON.stringify(s));
  }
  {
    const w = makePage();
    const future = { v: 99, theme: 'hub', random: false, palettes: {},
                     font: null, fontLock: false };
    w.document.cookie = cookieValue(future);
    w.localStorage.setItem('hardchatsTheme', 'bbs');
    w.eval(appearanceJs);
    check('shim: unknown-version cookie blocks adoption',
      JSON.stringify(readState(w.document)) === JSON.stringify(future));
  }
  {
    const w = makePage();
    w.eval(appearanceJs);
    check('fresh visitor: no cookie written',
      readState(w.document) === null);
    check('selector absent: graceful note, theme still applies',
      w.document.getElementById('theme-selector').textContent
        .includes('unavailable') &&
      w.document.documentElement.dataset.theme === 'phosphor');
  }

  // --- hub living-bg sync ----------------------------------------------
  {
    const w = makePage();
    let ensured = 0;
    w.__hardchatsHubBg = { ensure: () => { ensured++; } };
    w.eval(appearanceJs);
    check('hub sync: non-hub starts bg-off',
      w.document.body.classList.contains('bg-off'));
    w.document.documentElement.dataset.theme = 'hub';
    await sleep(50);
    check('hub sync: preview to hub clears bg-off + ensure()',
      !w.document.body.classList.contains('bg-off') && ensured >= 1,
      'ensured=' + ensured);
    w.document.documentElement.dataset.theme = 'phosphor';
    await sleep(50);
    check('hub sync: leaving hub restores bg-off',
      w.document.body.classList.contains('bg-off'));
  }

  // --- component mount (real component, rendered from themes repo) -----
  const { buildCatalogue } = await import(THEMES + '/selector/catalogue.mjs');
  const { renderSelectorJs } = await import(THEMES + '/selector/generate.mjs');
  const { loadDefinitions } = await import(THEMES + '/selector/build-vendored.mjs');
  const catalogue = buildCatalogue(loadDefinitions(THEMES));
  const selectorJs = renderSelectorJs(
    fs.readFileSync(THEMES + '/selector/selector.js', 'utf8'), catalogue);
  {
    const w = makePage();
    w.eval(selectorJs);
    w.eval(appearanceJs);
    await sleep(50);
    const doc = w.document;
    const groups = [...doc.querySelectorAll('.casu-group-title')]
      .map((e) => e.textContent);
    check('mount: single dashboard group (host has no own themes)',
      groups[0] === 'dashboard' && !groups.includes('hardchats'),
      JSON.stringify(groups));
    const cards = [...doc.querySelectorAll('.casu-card[data-theme-id]')]
      .map((e) => e.dataset.themeId);
    check('mount: only the four hardchats themes, config order',
      JSON.stringify(cards) ===
      JSON.stringify(['phosphor', 'bbs', 'terminal', 'hub']),
      JSON.stringify(cards));
    const pals = () => [...doc.querySelectorAll('.casu-palette')]
      .map((e) => e.dataset.paletteId);
    check('phosphor picker offers 3 palettes', pals().length === 3,
      JSON.stringify(pals()));
    doc.querySelector('.casu-card[data-theme-id="bbs"]').click();
    await sleep(50);
    check('bbs picker offers 8 palettes',
      pals().length === 8 && pals().includes('ansi') &&
      pals().includes('c64') && pals().includes('teal'),
      JSON.stringify(pals()));
    check('preview applies bbs to <html> without writing cookie',
      doc.documentElement.dataset.theme === 'bbs' &&
      readState(doc) === null);
    doc.querySelector('.casu-cancel').click();
    await sleep(50);
    check('cancel reverts to phosphor, still no cookie',
      doc.documentElement.dataset.theme === 'phosphor' &&
      readState(doc) === null);
    doc.querySelector('.casu-card[data-theme-id="terminal"]').click();
    await sleep(50);
    check('terminal picker offers 34 palettes', pals().length === 34,
      String(pals().length));
    doc.querySelector('.casu-card[data-theme-id="hub"]').click();
    await sleep(50);
    check('hub renders no palette section',
      pals().length === 0 &&
      doc.documentElement.dataset.palette === undefined);
    doc.querySelector('.casu-apply').click();
    await sleep(50);
    const s = readState(doc);
    check('apply writes casu-theme cookie (hub)',
      s && s.v === 1 && s.theme === 'hub' && s.random === false,
      JSON.stringify(s));
  }

  let fail = 0;
  for (const [st, name, extra] of results) {
    if (st === 'FAIL') fail++;
    console.log(st + ' ' + name + (extra ? ' — ' + extra : ''));
  }
  console.log((results.length - fail) + '/' + results.length + ' passed');
  process.exit(fail ? 1 : 0);
})().catch((e) => { console.error(e); process.exit(1); });
