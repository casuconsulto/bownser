#!/usr/bin/env bun
// Differential parity: python archive_service.py vs archive-js/service.js
// on identical synthetic logs/dbs, plus cross-version db reads
// (js-written db read by python and vice versa). Manual run:
//   bun archive-js/tests/differential.mjs
// Exits nonzero on any status/body mismatch (parsed-json compare;
// python float 1000.0 vs js 1000 and key order are not diffs).
import { mkdtempSync, mkdirSync, writeFileSync, appendFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const ROOT = dirname(dirname(dirname(fileURLToPath(import.meta.url))));
const TOKEN = "diff-token";
let failures = 0, cases = 0;

function seedLogs(logDir) {
  mkdirSync(logDir, { recursive: true });
  const ev = (i, ts, kw = {}) => ({ id: `id-${i}`, ts, type: "privmsg",
    channel: "#tcpdirect", nick: "sad", text: `banana split ${i}`, ...kw });
  const events = [];
  for (let i = 0; i < 30; i++) events.push(ev(i, 1000 + i));
  events.push(ev(99, 2000, { channel: "#Other", nick: "Alice", text: "banana elsewhere oz" }));
  events.push(ev(100, 2001, { channel: "someone", nick: "oz", text: "dm banana", echo: true }));
  events.push(ev(101, 2002, { type: "join", nick: "oz", text: "" }));
  events.push(ev(102, 2003, { type: "names", nick: "", text: "" }));
  events.push({ id: "art-1", ts: 3000, type: "privmsg", channel: "#tcpdirect",
    nick: "art_bot", text: "[ansi art block: 2 lines from art_bot]",
    is_art: true, burst_count: 2, art_lines: ["█ secretword █", "plain"],
    art_ids: ["id-raw-0"] });
  events.push(ev("raw-0", 2999.5, { nick: "art_bot", text: "█ secretword █" }));
  // synth-id event (no id), ms ts, unicode, quotes/percent text
  events.push({ ts: 1797034600000, type: "notice", channel: "#TCPDIRECT",
    nick: "zoë", text: "100%_sure \"quoted\" ünïcode" });
  writeFileSync(join(logDir, "irc-2026-12-01.ndjson"),
    events.map((e) => JSON.stringify(e) + "\n").join("") + "not json\n");
  writeFileSync(join(logDir, "irc-2026-12-02.ndjson"),
    JSON.stringify(ev(200, 4000, { text: "later banana" })) + "\n");
  writeFileSync(join(logDir, "other.ndjson"),
    JSON.stringify(ev(201, 4001, { text: "not imported" })) + "\n");
}

async function start(cmd, env, portNeedle) {
  const proc = Bun.spawn(cmd, { env: { ...process.env, ...env },
    stdout: "pipe", stderr: "pipe", cwd: ROOT });
  return proc;
}
async function waitHealth(port, proc) {
  const deadline = Date.now() + 10000;
  while (Date.now() < deadline) {
    try {
      const r = await fetch(`http://127.0.0.1:${port}/archive/health`,
        { headers: { Authorization: `Bearer ${TOKEN}` } });
      if (r.status === 200) return;
    } catch { /* not up yet */ }
    if (proc.exitCode !== null) throw new Error(`server exited ${proc.exitCode}`);
    await Bun.sleep(100);
  }
  throw new Error(`server on ${port} never healthy`);
}

const REQUESTS = [
  ["GET", "/archive/health", { token: TOKEN }],
  ["GET", "/archive/health", {}],
  ["GET", "/archive/health", { token: "wrong" }],
  ["GET", "/archive/health/", { token: TOKEN }],
  ["GET", "/archive/nope", { token: TOKEN }],
  ["GET", "/", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23tcpdirect", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23TCPDIRECT&limit=3", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23tcpdirect&limit=9999", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23tcpdirect&limit=0", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23tcpdirect&limit=-5", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23tcpdirect&before_ts=1010", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23tcpdirect&before_ts=abc", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23tcpdirect&limit=1.5", { token: TOKEN }],
  ["GET", "/archive/history", { token: TOKEN }],
  ["GET", "/archive/history?channel=%23nope", { token: TOKEN }],
  ["GET", "/archive/search?q=banana", { token: TOKEN }],
  ["GET", "/archive/search?q=banana+split&limit=2", { token: TOKEN }],
  ["GET", "/archive/search?q=secretword", { token: TOKEN }],
  ["GET", "/archive/search?q=banana&channel=%23other", { token: TOKEN }],
  ["GET", "/archive/search?q=banana&before_ts=2000&limit=2", { token: TOKEN }],
  ["GET", "/archive/search?q=%22banana%22+OR+split", { token: TOKEN }],
  ["GET", "/archive/search?q=100%25_sure", { token: TOKEN }],
  ["GET", "/archive/search?q=", { token: TOKEN }],
  ["GET", "/archive/search", { token: TOKEN }],
  ["GET", "/archive/search?q=zo%C3%AB", { token: TOKEN }],
  ["GET", "/archive/search?q=later", { token: TOKEN }],
  ["GET", "/archive/search?q=imported", { token: TOKEN }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { text_word: "oz" } } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { types: ["privmsg"], nick_not_in: ["oz"], text_word: "banana" }, limit: 3 } }],
  ["POST", "/archive/search", { token: TOKEN, body: { q: "banana", channel: "#other" } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { q: "banana split" } } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { channels: ["#tcpdirect"], since_ts: 2000, until_ts: 3000 } } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { text_contains: "BANANA" }, before_ts: 1010, limit: 2 } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { regex: ".*" } } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { types: "privmsg" } } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { nick_in: Array(33).fill("x") } } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { since_ts: 5, until_ts: 4 } } }],
  ["POST", "/archive/search", { token: TOKEN, body: {} }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: {} } }],
  ["POST", "/archive/search", { token: TOKEN, body: "not json" }],
  ["POST", "/archive/search", { token: TOKEN, body: [1, 2] }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: "x" } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { text_word: "banana" }, limit: "2" } }],
  ["POST", "/archive/search", { token: TOKEN, body: { predicate: { text_word: "banana" }, limit: 0 } }],
  ["POST", "/archive/history", { token: TOKEN, body: {} }],
  ["POST", "/archive/search", { body: { q: "banana" } }],
  ["PUT", "/archive/health", {}],
  ["DELETE", "/archive/health", { token: TOKEN }],
];

function canon(v) {
  if (Array.isArray(v)) return v.map(canon);
  if (v && typeof v === "object")
    return Object.fromEntries(Object.keys(v).sort().map((k) => [k, canon(v[k])]));
  return v;
}

async function runBattery(port) {
  const out = [];
  for (const [method, path, { token, body }] of REQUESTS) {
    const headers = {};
    if (token) headers.Authorization = `Bearer ${token}`;
    if (body !== undefined) headers["Content-Type"] = "application/json";
    const r = await fetch(`http://127.0.0.1:${port}${path}`, {
      method, headers,
      body: body === undefined ? undefined
        : typeof body === "string" ? body : JSON.stringify(body) });
    let json = null;
    try { json = await r.json(); } catch { /* 501 html */ }
    out.push([r.status, json]);
  }
  return out;
}

async function scenario(label, pyFirst) {
  const dir = mkdtempSync(join(tmpdir(), "archive-diff-"));
  const logs = join(dir, "logs");
  seedLogs(logs);
  const env = { ARCHIVE_TOKEN: TOKEN, ARCHIVE_DB: join(dir, "archive.db"),
    ARCHIVE_LOG_DIR: logs, ARCHIVE_TAIL_SEC: "3600" };
  const pyPort = 18714, jsPort = 18715;
  // first server imports the logs into the shared db; second server
  // then reads the other runtime's db (cross-version proof both ways
  // across the two scenarios), after one appended line each.
  const first = pyFirst
    ? await start(["python3", join(ROOT, "archive_service.py")],
        { ...env, ARCHIVE_PORT: String(pyPort) })
    : await start(["bun", join(ROOT, "archive-js", "service.js")],
        { ...env, ARCHIVE_PORT: String(jsPort) });
  await waitHealth(pyFirst ? pyPort : jsPort, first);
  const firstOut = await runBattery(pyFirst ? pyPort : jsPort);
  first.kill();
  await first.exited;
  appendFileSync(join(logs, "irc-2026-12-02.ndjson"),
    JSON.stringify({ id: "id-300", ts: 5000, type: "privmsg",
      channel: "#tcpdirect", nick: "sad", text: "appended banana" }) + "\n");
  const second = pyFirst
    ? await start(["bun", join(ROOT, "archive-js", "service.js")],
        { ...env, ARCHIVE_PORT: String(jsPort) })
    : await start(["python3", join(ROOT, "archive_service.py")],
        { ...env, ARCHIVE_PORT: String(pyPort) });
  await waitHealth(pyFirst ? jsPort : pyPort, second);
  const secondOut = await runBattery(pyFirst ? jsPort : pyPort);
  second.kill();
  await second.exited;
  // first vs second differ only by the appended row; compare the two
  // scenarios against each other instead (done by caller via return)
  console.log(`${label}: battery ${REQUESTS.length} cases x2 servers`);
  return { firstOut, secondOut };
}

const a = await scenario("py-imports, js-reads", true);
const b = await scenario("js-imports, py-reads", false);
for (const [label, x, y] of [
    ["py-first vs js-first (initial import)", a.firstOut, b.firstOut],
    ["js-after-py vs py-after-js (cross-version + append)", a.secondOut, b.secondOut]]) {
  for (let i = 0; i < REQUESTS.length; i++) {
    cases += 1;
    const [method, path] = REQUESTS[i];
    if (x[i][0] !== y[i][0] ||
        JSON.stringify(canon(x[i][1])) !== JSON.stringify(canon(y[i][1]))) {
      failures += 1;
      console.log(`DIFF ${label} ${method} ${path}`);
      console.log("  A:", x[i][0], JSON.stringify(x[i][1]).slice(0, 400));
      console.log("  B:", y[i][0], JSON.stringify(y[i][1]).slice(0, 400));
    }
  }
}
console.log(`differential: ${cases} comparisons, ${failures} diffs`);
process.exit(failures ? 1 : 0);
