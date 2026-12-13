// hub theme glue: loads the hub's own living-background scripts once
// (the shared single-source-of-truth files, same origin — no external
// loads) and runs the hub's measured glitch effects on headings.
// called by appearance.js when data-theme becomes hub (selector
// preview/apply/cancel + boot); inert for every other theme.
// the layer elements (#glyphField, #matrixLayer, #vhsStatic, #pockets,
// #scanSweep, #fx, .hub-pulse, .hub-edge, .hub-tracking) live in
// index.html and are display:none unless [data-theme="hub"] (hub-bg.css).
// leaving the hub theme adds body.bg-off, the system's own off-switch:
// the layers hide and the glyph twinkle pauses. the shared scripts
// have no unload — their timers keep ticking into hidden layers at
// negligible cost, and re-entering hub just removes bg-off again.
(function () {
  var loaded = false;
  var reduced = false;
  try { reduced = window.matchMedia('(prefers-reduced-motion: reduce)').matches; } catch (e) { /* no matchMedia */ }

  function loadScript(src, attrs) {
    var s = document.createElement('script');
    s.src = src;
    if (attrs) {
      for (var k in attrs) s.setAttribute(k, attrs[k]);
    }
    document.body.appendChild(s);
  }

  function ensure() {
    if (loaded) return;
    loaded = true;
    // quiet zones = the hardchats panes: the field calms behind them
    // so text sits on quiet ground while the margins keep the texture.
    loadScript('/assets/shared/js/glyph-field.js', {
      'data-quiet-sel': '.channels, .chat, .top, .settings, .login, .ctx-menu'
    });
    loadScript('/assets/shared/js/living-background.js');
    bandHeading();
    startGlitchTicker();
  }

  // the h1 carries two clipped copies of itself (hub-bg.css .banded).
  function bandHeading() {
    var h1 = document.querySelector('h1');
    if (!h1) return;
    if (!h1.getAttribute('data-text')) h1.setAttribute('data-text', h1.textContent);
    h1.classList.add('banded');
  }

  // one brief effect on one heading/chrome element every ~18-40s.
  // never on body text, never on the element under the cursor or
  // holding focus, never while the tab is hidden, fully off under
  // prefers-reduced-motion. a single shift — no strobing.
  var FX = ['fx-rgb', 'fx-jitter', 'fx-band'];
  function startGlitchTicker() {
    if (reduced) return;
    var tick = function () {
      var pool = document.querySelectorAll('h1, .chan-head, .users-toggle, .chan-label');
      if (pool.length) {
        var el = pool[Math.floor(Math.random() * pool.length)];
        if (el && !document.hidden && !el.contains(document.activeElement) && !(el.matches && el.matches(':hover'))) {
          var c = FX[Math.floor(Math.random() * FX.length)];
          el.classList.add('glitching', c);
          setTimeout(function () { el.classList.remove('glitching', c); }, 480);
        }
      }
      setTimeout(tick, 18000 + Math.random() * 22000);
    };
    setTimeout(tick, 12000 + Math.random() * 8000);
  }

  window.__hardchatsHubBg = { ensure: ensure };
})();
