// POST /api/bouncer/send — ui -> outbox. session cookie (or bearer session).
// body: { "channel": "#chan", "text": "...", "kind": "message" }
// kind: message | action | join | part. "/me ..." text is rewritten to an
// action here as well as in the ui, so either path behaves the same.
// multiline text is split here, into one outbox item per line: irc has
// no multiline message, and the split belongs at the api boundary, not
// in the ui (one post, many items) and not only in the daemon (whose
// echo is per outbox item — split here and each line gets its own echo,
// its own optimistic row, and its own ack, instead of one echo carrying
// the whole block). empty lines are skipped, each line is still capped
// at 500 chars, and a post over MAX_LINES_PER_SEND lines is rejected
// outright rather than silently truncated. "/me ..." applies to every
// line: a multiline /me is one action per line.
// the items are pushed to bouncer:outbox for the daemon to pop. they are
// NOT written to the channel history here: the daemon's ingest of its
// own echo is the single source of truth for the log, so a message can
// never appear twice. the ui renders what you sent optimistically until
// the echo arrives.

const lib = require('./_lib');

const KINDS = new Set(['message', 'action', 'join', 'part', 'close']);

module.exports = async (req, res) => {
  if (req.method !== 'POST') {
    res.setHeader('Allow', 'POST');
    return lib.sendError(res, 405, 'method not allowed');
  }
  if (!lib.requireUi(req, res)) return;
  if (!lib.kvConfigured()) return lib.sendError(res, 503, 'kv not configured');

  let body;
  try {
    body = await lib.readJson(req);
  } catch (e) {
    return lib.sendError(res, e.status || 400, 'invalid json');
  }
  // channel here is a conversation: #chan or a bare nick for a dm.
  const channel = lib.normalizeConversation(body.channel);
  if (!channel) return lib.sendError(res, 400, 'invalid channel');

  let kind = typeof body.kind === 'string' && KINDS.has(body.kind) ? body.kind : 'message';
  let text = typeof body.text === 'string' ? body.text : '';

  // closing a privmsg conversation: no irc traffic at all (you can't
  // part a query), just drop it from the ui list. no outbox item is
  // queued. a channel is closed with part, never with close.
  if (kind === 'close') {
    if (!lib.isDm(channel)) return lib.sendError(res, 400, 'close is for privmsg conversations; use part for channels');
    try {
      await lib.kv('SREM', lib.UI_CHANNELS_KEY, channel);
    } catch (e) {
      return lib.sendError(res, e.status || 502, 'kv unavailable');
    }
    return lib.sendJson(res, 200, { ok: true, closed: channel });
  }
  if ((kind === 'join' || kind === 'part') && lib.isDm(channel)) {
    return lib.sendError(res, 400, 'join/part are for channels, not privmsg conversations');
  }

  let lines;
  if (kind === 'join' || kind === 'part') {
    lines = [''];
  } else {
    if (text.startsWith('/me ')) { kind = 'action'; text = text.slice(4); }
    const rawLines = text.replace(/\r\n/g, '\n').replace(/\r/g, '\n').split('\n');
    if (rawLines.length > lib.MAX_LINES_PER_SEND) {
      return lib.sendError(res, 400, `at most ${lib.MAX_LINES_PER_SEND} lines per message`);
    }
    lines = [];
    for (const raw of rawLines) {
      const cleaned = lib.cleanText(raw);
      if (cleaned === null) {
        // cleanText returns null for an empty line AND for a line over
        // the cap (500 visible chars, formatting excluded); only the
        // latter is an error — empty lines are skipped (a line of
        // bare formatting codes is empty), long lines are rejected
        // with the reason named.
        if (lib.stripIrcFormatting(raw).trim()) return lib.sendError(res, 400, 'each line is at most 500 chars');
        continue;
      }
      lines.push(cleaned);
    }
    if (!lines.length) return lib.sendError(res, 400, 'text is required');
  }

  const now = Date.now();
  const items = lines.map((line, i) => ({ id: lib.newId(), ts: now + i, channel, text: line, kind }));
  try {
    await lib.kvPipeline(items.map((item) => ['RPUSH', 'bouncer:outbox', JSON.stringify(item)]));
    // bouncer:channels is the daemon's channel set — a nick is not a
    // channel and never lands there.
    if (!lib.isDm(channel)) await lib.kv('SADD', 'bouncer:channels', channel);
    // the ui list only changes on an explicit join / part from the ui.
    // sending a message to a channel does not add it to the list.
    // a dm is the exception: sending one opens the conversation, and
    // it stays listed until it is closed.
    if (kind === 'join') await lib.kv('SADD', lib.UI_CHANNELS_KEY, channel);
    if (kind === 'part') await lib.kv('SREM', lib.UI_CHANNELS_KEY, channel);
    if (lib.isDm(channel) && (kind === 'message' || kind === 'action')) {
      await lib.kv('SADD', lib.UI_CHANNELS_KEY, channel);
    }
  } catch (e) {
    return lib.sendError(res, e.status || 502, 'kv unavailable');
  }
  return lib.sendJson(res, 200, { ok: true, id: items[0].id, ids: items.map((i) => i.id), count: items.length });
};
