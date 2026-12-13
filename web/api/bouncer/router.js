// /api/bouncer/router — the single bouncer serverless function.
// every bouncer url rewrites here (see vercel.json) with ?route=<name>:
// the hub is on vercel's hobby plan, capped at 12 functions, and the
// bouncer alone used to be 11 files (7 routes + 4 push routes). the
// handlers live in this same dir as underscore-prefixed modules —
// vercel does not make functions out of _-prefixed files, the same
// convention _lib.js and _push.js already rely on — and this file
// dispatches to them by the route param. the public urls never change:
// /api/bouncer/ingest, /messages, /users, /send, /outbox, /ack, /auth,
// /status, /archive, /prune, /push/config, /push/subscribe,
// /push/unsubscribe all still
// answer at their own urls, so the daemon and the ui need no changes.
// /api/bouncer/push/test is gone entirely (removed dec 9, 2026 —
// oz: not necessary): it 404s now, and the ui no longer offers it.
//
// the requires below are STATIC on purpose: vercel's bundler only
// includes files it can see in literal require() calls. a dynamic
// require('./_' + name) looks fine in node and passes every local
// test, but the deployed bundle ships without the handler files and
// every call dies with FUNCTION_INVOCATION_FAILED — which is exactly
// what the first router deploy did (dec 9, 2026). do not "simplify"
// this into a dynamic require.
const lib = require('./_lib');

const HANDLERS = {
  ack: require('./_ack'),
  archive: require('./_archive'),
  auth: require('./_auth'),
  ingest: require('./_ingest'),
  messages: require('./_messages'),
  outbox: require('./_outbox'),
  prune: require('./_prune'),
  send: require('./_send'),
  status: require('./_status'),
  'upload-token': require('./_upload-token'),
  'push-config': require('./_push-config'),
  'push-subscribe': require('./_push-subscribe'),
  'push-unsubscribe': require('./_push-unsubscribe'),
};

module.exports = async (req, res) => {
  const q = lib.queryOf(req);
  const route = typeof q.route === 'string' ? q.route : '';
  const handler = HANDLERS[route];
  if (!handler) return lib.sendError(res, 404, 'unknown bouncer route');
  return handler(req, res);
};
