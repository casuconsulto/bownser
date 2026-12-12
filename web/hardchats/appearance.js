// appearance.js — unified theme selector adoption for hardchats.
//
// the picker itself is the shared component from
// themes.casuconsulto.click (selector.js, loaded deferred just
// before this file; contract: CONTRACT.md in ozmos343/themes). it
// owns theme/palette/font state, preview/apply/cancel, and the
// casu-theme cookie that remembers the pick across the whole site.
// this file owns: mounting it in the settings panel, transcribing
// the pre-adoption hardchats* localStorage keys into the cookie
// once, and telling the hub living background when hub is active.
//
// model (oz, dec 10-11, 2026): a theme is a reskin, a palette is a
// color scheme inside a theme, font follows theme unless locked.
// hardchats offers phosphor/bbs/terminal/hub only — the four themes
// it has structural css for (style.css reskins + vendored colors in
// themes.css); a cookie pick from another project falls back to
// phosphor here, cookie preserved. defaults: phosphor + gohu.
// symbols is fallback-only, never selectable, not in FONTS.
(function () {
  'use strict';
  var FONT_KEY = 'hardchatsFont';       // legacy, read once by the shim
  var THEME_KEY = 'hardchatsTheme';     // legacy
  var PALETTE_KEY = 'hardchatsPalette'; // legacy, single slug (not per-theme)
  var SCHEME_KEY = 'hardchatsScheme';   // legacy, terminal only, older still
  var THEME_DEFAULT = 'phosphor';
  var FONTS = ['gohu', '3270', 'bigblueterm', 'daddytimemono',
    'departuremono', 'fantasquesansm', 'hack', 'heavydata', 'hurmit',
    'iosevkatermslab', 'lekton', 'monofur', 'monoid', 'mononoki',
    'mplus', 'opendyslexic', 'profont', 'proggyclean', 'shuretechmono',
    'terminess', 'system'];
  var THEMES = ['phosphor', 'bbs', 'terminal', 'hub'];
  // preferred font per theme — the shim compares the legacy font
  // against this to decide whether it was a manual pick.
  var THEME_FONTS = { phosphor: 'gohu', bbs: 'bigblueterm',
                      terminal: 'mononoki', hub: 'gohu' };
  // legacy palette slugs -> central slugs. phosphor's P1/P3/P4 and
  // bbs's four grounds were local names; the selector writes central
  // names into the cookie, and themes.css (vendored from the central
  // definitions) has rules for the central names only. bbs-ice (navy
  // ground, ice-blue text) maps to teal, the closest central ground;
  // ansi is the central navy default. terminal slugs already match.
  var PALETTE_MAP = {
    'p1-green': ['phosphor', 'green'],
    'p3-amber': ['phosphor', 'amber'],
    'p4-white': ['phosphor', 'white'],
    'bbs-amber': ['bbs', 'amber'],
    'bbs-green': ['bbs', 'green'],
    'bbs-ice': ['bbs', 'teal'],
    'bbs-magenta': ['bbs', 'magenta'],
  };
  var TERMINAL_PALETTES = ['afterglow', 'argonaut', 'atom', 'ayu-dark',
    'ayu-light', 'ayu-mirage', 'batman', 'catppuccin-frappe',
    'catppuccin-latte', 'catppuccin-macchiato', 'catppuccin-mocha',
    'dracula', 'everforest-dark', 'everforest-light', 'gruvbox-dark',
    'gruvbox-light', 'kanagawa', 'kanagawa-lotus', 'monokai',
    'night-owl', 'nord', 'one-dark', 'one-light', 'oxocarbon',
    'rose-pine', 'rose-pine-dawn', 'rose-pine-moon', 'solarized-dark',
    'solarized-light', 'tango-dark', 'tokyo-night', 'tomorrow-night',
    'tomorrow-night-bright', 'ubuntu'];

  function lsGet(key) {
    try { return localStorage.getItem(key); } catch (e) { return null; }
  }

  // ---- migration shim ----------------------------------------------
  // pre-adoption picks live in hardchatsTheme / hardchatsFont /
  // hardchatsPalette (+ legacy hardchatsScheme, terminal only). on
  // first load with no casu-theme cookie, transcribe them into the
  // cookie — the contract's one sanctioned write besides Apply,
  // carrying the user's existing pick, not inventing one. after
  // that the cookie is the only theme state; the old keys are never
  // written again. a legacy font that differs from the theme's
  // preferred font was a manual pick that persisted across reloads
  // in the old model, so it transcribes as locked — same look, and
  // oz can unlock it in the selector. a font equal to the preferred
  // one transcribes as unlocked, so theme-follow keeps working
  // exactly as before. a cookie with a contract version we don't
  // understand blocks adoption entirely: never overwritten.
  function cookieState() {
    var parts = document.cookie ? document.cookie.split(';') : [];
    for (var i = 0; i < parts.length; i++) {
      var part = parts[i].trim();
      if (part.indexOf('casu-theme=') === 0) {
        try {
          var s = JSON.parse(decodeURIComponent(part.slice(11)));
          return (s && s.v === 1) ? s : 'unknown-version';
        } catch (e) { return 'unknown-version'; }
      }
    }
    return null;
  }
  function adoptLegacy() {
    if (cookieState()) return; // cookie wins; never overwrite
    var theme = lsGet(THEME_KEY);
    var font = lsGet(FONT_KEY);
    var palette = lsGet(PALETTE_KEY);
    var scheme = lsGet(SCHEME_KEY);
    if (!theme && !font && !palette && !scheme) return;
    if (THEMES.indexOf(theme) < 0) theme = THEME_DEFAULT;
    var palettes = {};
    // the legacy palette was one slug, not per-theme; its owner is
    // whichever theme the slug belongs to (switching themes never
    // clobbered the stored slug, so it may belong to a theme other
    // than the current one — transcribe it under its owner).
    if (palette && PALETTE_MAP[palette]) {
      palettes[PALETTE_MAP[palette][0]] = PALETTE_MAP[palette][1];
    } else if (palette && TERMINAL_PALETTES.indexOf(palette) >= 0) {
      palettes.terminal = palette;
    }
    if (!palettes.terminal && scheme &&
        TERMINAL_PALETTES.indexOf(scheme) >= 0) {
      palettes.terminal = scheme;
    }
    var state = {
      v: 1, theme: theme, random: false, palettes: palettes,
      font: null, fontLock: false,
    };
    if (font && FONTS.indexOf(font) > -1 && font !== THEME_FONTS[theme]) {
      state.font = font;
      state.fontLock = true;
    }
    var secure = window.location.protocol === 'https:' ? '; Secure' : '';
    document.cookie = 'casu-theme=' +
      encodeURIComponent(JSON.stringify(state)) +
      '; Domain=.casuconsulto.click; Path=/; Max-Age=31536000; SameSite=Lax' +
      secure;
  }

  // ---- hub living background ---------------------------------------
  // the component previews/applies/cancels by setting data-theme on
  // <html>; watch it rather than hooking every path, so preview,
  // apply, cancel and boot all gate the living background the same
  // way. entering hub loads the hub scripts once (hub-bg.js);
  // leaving adds body.bg-off, the system's own off-switch.
  function syncHub() {
    var hub = document.documentElement.dataset.theme === 'hub';
    if (hub) {
      document.body.classList.remove('bg-off');
      if (window.__hardchatsHubBg) window.__hardchatsHubBg.ensure();
    } else {
      document.body.classList.add('bg-off');
    }
  }
  var hubObserver = null;
  function watchHub() {
    if (hubObserver || typeof MutationObserver === 'undefined') return;
    hubObserver = new MutationObserver(syncHub);
    hubObserver.observe(document.documentElement, {
      attributes: true, attributeFilter: ['data-theme'],
    });
  }

  // ---- selector mount ----------------------------------------------
  var mountHandle = null;
  function mountSelector() {
    var el = document.getElementById('theme-selector');
    if (!el || mountHandle) return;
    if (!window.CasuThemes) {
      // endpoint down: progressive enhancement — theme still
      // applies from the boot snippet, selector just absent, chat
      // fully usable.
      el.innerHTML = '<p class="note">theme selector unavailable ' +
        'right now — your current theme still applies.</p>';
      return;
    }
    el.innerHTML = '';
    mountHandle = window.CasuThemes.mount(el, {
      host: 'hardchats',
      defaultTheme: THEME_DEFAULT,
      themes: THEMES.slice(),
      fonts: FONTS.slice(),
      mode: 'both',
    });
  }

  function init() {
    adoptLegacy();
    mountSelector();
    watchHub();
    syncHub();
  }

  window.__hardchatsAppearance = {
    init: init,
    adoptLegacy: adoptLegacy,
    mountSelector: mountSelector,
    syncHub: syncHub,
    FONTS: FONTS,
    THEMES: THEMES,
    PALETTE_MAP: PALETTE_MAP,
  };
  init();
})();
