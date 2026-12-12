// kv stale-key prune tests (dec 11, 2026).
//
// covers api/bouncer/_prune.js end to end with the upstash rest
// pipeline faked at the fetch boundary: daemon-only auth, dry_run
// defaulting true and deleting nothing, ui-set + default-channel
// protection, recent-message protection, unparseable-ts protection,
// empty-list candidates, live deletion of msgs+users only, the
// per-run cap, and max_age_days validation.
//
// usage: node tests/test-prune.js   (exit 0 = all pass)
const path = require('path');

const results = [];
function check(name, ok, extra) {
  results.push([ok ? 'PASS' : 'FAIL', name, extra || '']);
}

const DAY = 24 * 60 * 60 * 1000;
const NOW = Date.now();
const msg = (ts) => JSON.stringify({ id: 'x', ts, type: 'message', nick: 'n', text: 'hi' });

// fake kv state: lists, sets, and a log of every command seen.
let lists; let sets; let commandLog;
function resetKv() {
  lists = new Map([
    ['bouncer:msgs:#tcpdirect', [msg(NOW - 90 * DAY)]], // default: protected
    ['bouncer:msgs:#uichan', [msg(NOW - 90 * DAY)]],    // in ui set: protected
    ['bouncer:msgs:somedm', [msg(NOW - 90 * DAY)]],     // dm in ui set: protected
    ['bouncer:msgs:#recent', [msg(NOW - 2 * DAY)]],     // recent: protected
    ['bouncer:msgs:#stale', [msg(NOW - 60 * DAY), msg(NOW - 45 * DAY)]],
    ['bouncer:msgs:#empty', []],
    ['bouncer:msgs:#garbage', ['not json']],
    ['bouncer:users:#stale', ['{"users":[]}']],
  ]);
  sets = new Map([['bouncer:ui-channels', new Set(['#uichan', 'somedm'])]]);
  commandLog = [];
}

function runCommand(cmd) {
  commandLog.push(cmd);
  const [op, ...args] = cmd;
  switch (String(op).toUpperCase()) {
    case 'SCAN': {
      // one round, everything matching, cursor back to 0.
      const pattern = args[args.indexOf('MATCH') + 1].replace(/\*$/, '');
      const keys = [...lists.keys()].filter((k) => k.startsWith(pattern));
      return ['0', keys];
    }
    case 'SMEMBERS': return [...(sets.get(args[0]) || [])];
    case 'LRANGE': {
      const list = lists.get(args[0]) || [];
      return list.length ? [list[list.length - 1]] : [];
    }
    case 'LLEN': return (lists.get(args[0]) || []).length;
    case 'DEL': {
      let n = 0;
      for (const key of args) if (lists.delete(key)) n += 1;
      return n;
    }
    default: throw new Error(`fake kv: unhandled ${op}`);
  }
}

process.env.KV_REST_API_URL = 'https://kv.example.test';
process.env.KV_REST_API_TOKEN = 'kv-token-for-test';
process.env.BOUNCER_API_TOKEN = 'daemon-token-for-test';
global.fetch = async (url, opts) => {
  const commands = JSON.parse(opts.body);
  const isPipeline = String(url).endsWith('/pipeline');
  const batch = isPipeline ? commands : [commands];
  return {
    ok: true,
    status: 200,
    json: async () => batch.map((c) => ({ result: runCommand(c) })),
  };
};

const prune = require(path.join(__dirname, '..', '..', 'api', 'bouncer', '_prune'));

function fakeReq(body, opts) {
  opts = opts || {};
  return {
    method: opts.method || 'POST',
    headers: opts.headers !== undefined ? opts.headers
      : { authorization: 'Bearer daemon-token-for-test' },
    body,
  };
}
function fakeRes() {
  return {
    statusCode: null, payload: null, headers: {},
    setHeader(k, v) { this.headers[k] = v; },
    status(code) { this.statusCode = code; return this; },
    json(obj) { this.payload = obj; return this; },
  };
}
async function call(body, opts) {
  const res = fakeRes();
  await prune(fakeReq(body, opts), res);
  return res;
}

(async () => {
  // auth: no bearer, wrong bearer, ui-ish bearer all 401; GET 405.
  resetKv();
  check('no auth -> 401', (await call({}, { headers: {} })).statusCode === 401);
  check('wrong bearer -> 401',
    (await call({}, { headers: { authorization: 'Bearer nope' } })).statusCode === 401);
  check('GET -> 405', (await call({}, { method: 'GET' })).statusCode === 405);
  check('auth failures delete nothing',
    !commandLog.some((c) => c[0] === 'DEL'));

  // dry run is the default and deletes nothing.
  resetKv();
  let res = await call({});
  check('default dry_run true', res.statusCode === 200 && res.payload.dry_run === true);
  check('candidates = stale + empty only',
    JSON.stringify(res.payload.candidates.map((c) => c.channel).sort())
      === JSON.stringify(['#empty', '#stale']),
    JSON.stringify(res.payload.candidates));
  const stale = res.payload.candidates.find((c) => c.channel === '#stale');
  check('candidate carries last_ts + count',
    stale && stale.count === 2 && Math.abs(stale.last_ts - (NOW - 45 * DAY)) < 5000);
  check('empty candidate last_ts null',
    res.payload.candidates.find((c) => c.channel === '#empty').last_ts === null);
  check('dry run deleted [] and issued no DEL',
    res.payload.deleted.length === 0 && !commandLog.some((c) => c[0] === 'DEL'));
  check('scanned counts msgs keys only', res.payload.scanned === 7);

  // explicit dry_run:true same; wider window protects #stale.
  resetKv();
  res = await call({ dry_run: true, max_age_days: 60 });
  check('max_age_days 60 protects 45d-old channel',
    res.payload.candidates.every((c) => c.channel !== '#stale'));
  check('bad max_age_days -> 400', (await call({ max_age_days: 0 })).statusCode === 400);
  check('non-numeric max_age_days -> 400',
    (await call({ max_age_days: 'soon' })).statusCode === 400);

  // live run deletes msgs+users for candidates only.
  resetKv();
  res = await call({ dry_run: false, max_age_days: 30 });
  check('live deleted lists candidates',
    JSON.stringify([...res.payload.deleted].sort())
      === JSON.stringify(['#empty', '#stale']));
  check('live removed stale msgs + users keys',
    !lists.has('bouncer:msgs:#stale') && !lists.has('bouncer:users:#stale'));
  check('live kept ui/default/recent/garbage keys',
    ['#tcpdirect', '#uichan', 'somedm', '#recent', '#garbage']
      .every((c) => lists.has(`bouncer:msgs:${c}`)));

  // per-run cap: 60 stale channels -> 50 deleted, capped flagged.
  resetKv();
  lists.clear();
  for (let i = 0; i < 60; i += 1) {
    lists.set(`bouncer:msgs:#old${i}`, [msg(NOW - (40 + i) * DAY)]);
  }
  res = await call({ dry_run: false });
  check('cap: 50 deleted of 60 candidates, capped true',
    res.payload.candidates.length === 60
      && res.payload.deleted.length === 50
      && res.payload.capped === true);
  check('cap deletes oldest first',
    res.payload.deleted.includes('#old59') && !res.payload.deleted.includes('#old0'));

  // no secrets in any response payload.
  check('response carries no tokens',
    !JSON.stringify(res.payload).includes('token-for-test'));

  let failed = 0;
  for (const [status, name, extra] of results) {
    if (status === 'FAIL') failed += 1;
    console.log(`${status} ${name}${extra ? ` — ${extra}` : ''}`);
  }
  console.log(`\n${results.length - failed}/${results.length} passed`);
  process.exit(failed ? 1 : 0);
})();
