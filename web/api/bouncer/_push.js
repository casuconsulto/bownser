// api/bouncer/_push.js — zero-dependency web push sender (RFC 8291 aes128gcm
// + RFC 8292 VAPID). node built-ins only (crypto + global fetch), no npm
// deps, matching _lib.js. the construction here mirrors what web-push /
// http_ece do, so a payload encrypted by this file decrypts with their
// decryptor and vice versa — verified in /tmp/pushref/test-push.js before
// this shipped (see the test notes at the bottom of that script).
//
// env:
//   VAPID_PUBLIC_KEY   — base64url P-256 public key (65 bytes)
//   VAPID_PRIVATE_KEY  — base64url P-256 private key (32 bytes)
//   VAPID_SUBJECT      — mailto: or https: contact, e.g. mailto:oz@…
//
// subscriptions live in the same kv as the rest of the bouncer:
//   bouncer:push:subs — a set of canonical subscription JSON strings.

const crypto = require('crypto');
const lib = require('./_lib');

const SUBS_KEY = 'bouncer:push:subs';
const TTL_SECONDS = 2419200; // 4 weeks, the web-push default
const SEND_TIMEOUT_MS = 8000;
const RECORD_SIZE = 4096;

function b64url(buf) { return Buffer.from(buf).toString('base64url'); }
function unb64url(s) { return Buffer.from(String(s), 'base64url'); }

function vapidConfig() {
  return {
    publicKey: process.env.VAPID_PUBLIC_KEY || '',
    privateKey: process.env.VAPID_PRIVATE_KEY || '',
    subject: process.env.VAPID_SUBJECT || 'https://casuconsulto.click',
  };
}

function vapidConfigured() {
  const c = vapidConfig();
  return Boolean(c.publicKey && c.privateKey && c.subject);
}

// ---------------------------------------------------------------- hkdf ---

// HKDF as defined in RFC 5869, SHA-256. crypto.hkdf exists in node, but the
// explicit form keeps the info-string construction visible and testable.
function hkdfExtract(salt, ikm) {
  return crypto.createHmac('sha256', salt).update(ikm).digest();
}

function hkdfExpand(prk, info, len) {
  let out = Buffer.alloc(0);
  let t = Buffer.alloc(0);
  let counter = 0;
  while (out.length < len) {
    counter += 1;
    const h = crypto.createHmac('sha256', prk);
    h.update(t);
    h.update(info);
    h.update(Buffer.from([counter]));
    t = h.digest();
    out = Buffer.concat([out, t]);
  }
  return out.subarray(0, len);
}

function hkdf(salt, ikm, info, len) {
  return hkdfExpand(hkdfExtract(salt, ikm), info, len);
}

// ------------------------------------------------------------- encrypt ---
// aes128gcm (RFC 8291 §3): one record, header = salt || rs || keyid-len ||
// sender-public-key, body = AES-128-GCM(cek, nonce, payload || 0x02) + tag.
// the shared secret is first run through the web-push HKDF with the auth
// secret: IKM = HKDF(auth, ECDH, "WebPush: info\0" || receiver-pub ||
// sender-pub, 32).

function encryptPayload(sub, payloadBuf) {
  const receiverPub = unb64url(sub.keys.p256dh);
  const authSecret = unb64url(sub.keys.auth);
  if (receiverPub.length !== 65) throw new Error('subscription p256dh must be 65 bytes');
  if (authSecret.length < 16) throw new Error('subscription auth must be at least 16 bytes');

  const ecdh = crypto.createECDH('prime256v1');
  const senderPub = ecdh.generateKeys();
  const sharedSecret = ecdh.computeSecret(receiverPub);

  const ikm = hkdf(
    authSecret,
    sharedSecret,
    Buffer.concat([Buffer.from('WebPush: info\0', 'ascii'), receiverPub, senderPub]),
    32
  );

  const salt = crypto.randomBytes(16);
  const prk = hkdfExtract(salt, ikm);
  const cek = hkdfExpand(prk, Buffer.from('Content-Encoding: aes128gcm\0', 'ascii'), 16);
  const nonce = hkdfExpand(prk, Buffer.from('Content-Encoding: nonce\0', 'ascii'), 12);
  // record 0: the nonce is the base nonce (counter 0 xors nothing).

  const plaintext = Buffer.concat([payloadBuf, Buffer.from([0x02])]);
  const cipher = crypto.createCipheriv('aes-128-gcm', cek, nonce);
  const ciphertext = Buffer.concat([
    cipher.update(plaintext),
    cipher.final(),
    cipher.getAuthTag(), // 16 bytes
  ]);

  const header = Buffer.alloc(16 + 4 + 1);
  salt.copy(header, 0);
  header.writeUInt32BE(RECORD_SIZE, 16);
  header.writeUInt8(senderPub.length, 20);
  return Buffer.concat([header, senderPub, ciphertext]);
}

// ---------------------------------------------------------------- vapid ---
// RFC 8292: JWT signed ES256, header {typ:JWT, alg:ES256}, payload
// {aud: push-service origin, exp: now + 12h, sub: subject}. node signs
// ES256 with dsaEncoding 'ieee-p1363', which yields the raw R||S JWS
// wants directly — no DER wrangling.

function vapidJwt(audience) {
  const { publicKey, privateKey, subject } = vapidConfig();
  const pub = unb64url(publicKey);
  const priv = unb64url(privateKey);
  if (pub.length !== 65) throw new Error('VAPID_PUBLIC_KEY must decode to 65 bytes');
  if (priv.length !== 32) throw new Error('VAPID_PRIVATE_KEY must decode to 32 bytes');

  const key = crypto.createPrivateKey({
    key: {
      kty: 'EC',
      crv: 'P-256',
      x: b64url(pub.subarray(1, 33)),
      y: b64url(pub.subarray(33, 65)),
      d: b64url(priv),
    },
    format: 'jwk',
  });

  const header = b64url(Buffer.from(JSON.stringify({ typ: 'JWT', alg: 'ES256' })));
  const payload = b64url(Buffer.from(JSON.stringify({
    aud: audience,
    exp: Math.floor(Date.now() / 1000) + 12 * 60 * 60,
    sub: subject,
  })));
  const signingInput = `${header}.${payload}`;
  const sig = crypto.sign('sha256', Buffer.from(signingInput), { key, dsaEncoding: 'ieee-p1363' });
  return `${signingInput}.${b64url(sig)}`;
}

function vapidAuthHeader(endpoint) {
  const { publicKey } = vapidConfig();
  const audience = new URL(endpoint).origin;
  return `vapid t=${vapidJwt(audience)}, k=${publicKey}`;
}

// ------------------------------------------------------------------ send ---

async function sendPush(sub, payloadObj) {
  const payload = Buffer.from(JSON.stringify(payloadObj), 'utf8');
  const body = encryptPayload(sub, payload);
  const controller = new AbortController();
  const timer = setTimeout(() => controller.abort(), SEND_TIMEOUT_MS);
  try {
    const res = await fetch(sub.endpoint, {
      method: 'POST',
      headers: {
        TTL: String(TTL_SECONDS),
        'Content-Type': 'application/octet-stream',
        'Content-Encoding': 'aes128gcm',
        Urgency: 'normal',
        Authorization: vapidAuthHeader(sub.endpoint),
      },
      body,
      signal: controller.signal,
    });
    return { status: res.status, ok: res.ok };
  } finally {
    clearTimeout(timer);
  }
}

// --------------------------------------------------------- subscriptions ---

function validSubscription(sub) {
  return Boolean(
    sub && typeof sub === 'object' &&
    typeof sub.endpoint === 'string' && sub.endpoint.startsWith('https://') &&
    sub.keys && typeof sub.keys === 'object' &&
    typeof sub.keys.p256dh === 'string' && typeof sub.keys.auth === 'string' &&
    unb64url(sub.keys.p256dh).length === 65 &&
    unb64url(sub.keys.auth).length >= 16
  );
}

function canonicalSubscription(sub) {
  return JSON.stringify({
    endpoint: sub.endpoint,
    keys: { p256dh: sub.keys.p256dh, auth: sub.keys.auth },
  });
}

async function listSubscriptions() {
  const members = await lib.kv('SMEMBERS', SUBS_KEY);
  const out = [];
  for (const m of members || []) {
    try {
      const sub = JSON.parse(m);
      if (validSubscription(sub)) out.push({ raw: m, sub });
    } catch { /* corrupt member: ignored, pruned on next fan-out failure */ }
  }
  return out;
}

async function addSubscription(sub) {
  if (!validSubscription(sub)) throw Object.assign(new Error('invalid subscription'), { status: 400 });
  const raw = canonicalSubscription(sub);
  await lib.kv('SADD', SUBS_KEY, raw);
  return raw;
}

async function removeSubscription(raw) {
  await lib.kv('SREM', SUBS_KEY, raw);
}

async function removeSubscriptionByEndpoint(endpoint) {
  const list = await listSubscriptions();
  let removed = 0;
  for (const { raw, sub } of list) {
    if (sub.endpoint === endpoint) {
      await removeSubscription(raw);
      removed += 1;
    }
  }
  return removed;
}

// --------------------------------------------------------------- fan-out ---
// one push per message per subscription. messages are the normalized stored
// messages from ingest; callers filter to the types worth pushing first.
// a 410/404 from the push service means the subscription is gone — prune
// it so the set doesn't rot. never throws: push is best-effort, the ingest
// it rides on must not fail because a push did.
// opts.ownNick: the daemon's own nick (oz[bouncer]). its echo comes
// back from the irc server as an inbound message, so the direction
// filter alone doesn't catch it — without the nick check, oz gets a
// push notification for his own messages. (dec 7, 2026.)
// the notification payload for one stored message. the body is
// plain text: irc formatting is stripped whole, color digits
// included — a push that reads "04,12hello" is the digit leak, and
// a phone notification has no use for bold codes either. an art
// summary keeps its summary text; a body that was formatting alone
// (or an art block with no summary) still says something.
function pushPayload(m) {
  const plain = lib.stripIrcFormatting(m.text || '').trim();
  const body = plain
    ? (m.type === 'action' ? `* ${m.nick} ${plain}` : plain)
    : (m.is_art || (Array.isArray(m.art_lines) && m.art_lines.length) ? 'ansi art' : '');
  return {
    title: `${m.channel} — ${m.nick}`,
    body,
    channel: m.channel,
    id: m.id,
    ts: m.ts,
    // deep-link: tapping the notification opens this channel, not
    // whatever channel the app happened to be sitting on.
    url: '/hardchats/?channel=' + encodeURIComponent(m.channel),
  };
}

async function fanOut(messages, opts) {
  const result = { sent: 0, gone: 0, errors: 0, subs: 0 };
  if (!messages || !messages.length) return result;
  const ownNick = opts && typeof opts.ownNick === 'string' ? opts.ownNick.toLowerCase() : null;
  const pushable = ownNick
    ? messages.filter((m) => String(m.nick || '').toLowerCase() !== ownNick)
    : messages;
  if (!pushable.length) return result;
  if (!vapidConfigured() || !lib.kvConfigured()) return { ...result, skipped: true };
  let subs;
  try {
    subs = await listSubscriptions();
  } catch {
    return { ...result, errors: 1 };
  }
  result.subs = subs.length;
  if (!subs.length) return result;

  const jobs = [];
  for (const m of pushable) {
    const payload = pushPayload(m);
    for (const { raw, sub } of subs) {
      jobs.push(
        sendPush(sub, payload)
          .then(async (r) => {
            if (r.ok) result.sent += 1;
            else if (r.status === 410 || r.status === 404) {
              result.gone += 1;
              try { await removeSubscription(raw); } catch { /* best-effort */ }
            } else result.errors += 1;
          })
          .catch(() => { result.errors += 1; })
      );
    }
  }
  await Promise.allSettled(jobs);
  return result;
}

module.exports = {
  SUBS_KEY,
  vapidConfig,
  vapidConfigured,
  validSubscription,
  canonicalSubscription,
  listSubscriptions,
  addSubscription,
  removeSubscription,
  removeSubscriptionByEndpoint,
  sendPush,
  pushPayload,
  fanOut,
  // test hooks — not used by the endpoints, only by /tmp/pushref/test-push.js
  _internals: { encryptPayload, vapidJwt, hkdf, hkdfExtract, hkdfExpand },
};
