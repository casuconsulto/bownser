// http surface: auth, routes, status codes, tail import.
import { describe, test, expect, beforeAll, afterAll } from "bun:test";
import { mkdtempSync, mkdirSync, rmSync, writeFileSync, appendFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, dirname } from "node:path";
import { fileURLToPath } from "node:url";

const HERE = dirname(fileURLToPath(import.meta.url));
let dir, proc, base;
const TOKEN = "test-token-123";

beforeAll(async () => {
  dir = mkdtempSync(join(tmpdir(), "archive-js-svc-"));
  mkdirSync(join(dir, "logs"));
  const ev = (i, ts, text) => JSON.stringify({ id: `id-${i}`, ts,
    type: "privmsg", channel: "#tcpdirect", nick: "sad", text }) + "\n";
  writeFileSync(join(dir, "logs", "irc-2026-12-01.ndjson"),
    ev(1, 1000, "secret banana") + ev(2, 1001, "second"));
  proc = Bun.spawn([process.execPath, join(HERE, "..", "service.js")], {
    env: { ...process.env, ARCHIVE_TOKEN: TOKEN,
      ARCHIVE_DB: join(dir, "archive.db"),
      ARCHIVE_LOG_DIR: join(dir, "logs"),
      ARCHIVE_PORT: "0", ARCHIVE_TAIL_SEC: "0.2" },
    stdout: "pipe", stderr: "pipe",
  });
  // ARCHIVE_PORT=0 -> bun picks a port but the log line prints 0;
  // instead poll a fixed scan is fragile, so read the log line.
  const reader = proc.stdout.getReader();
  const dec = new TextDecoder();
  let buf = "";
  const deadline = Date.now() + 5000;
  while (!buf.includes("archive service on") && Date.now() < deadline) {
    const { value, done } = await reader.read();
    if (done) break;
    buf += dec.decode(value);
  }
  reader.releaseLock();
  const m = buf.match(/127\.0\.0\.1:(\d+)/);
  if (!m || m[1] === "0") throw new Error(`no port in log: ${buf}`);
  base = `http://127.0.0.1:${m[1]}`;
});
afterAll(() => { proc?.kill(); rmSync(dir, { recursive: true, force: true }); });

async function req(path, { token, method = "GET", body } = {}) {
  const headers = {};
  if (token) headers.Authorization = `Bearer ${token}`;
  if (body !== undefined) headers["Content-Type"] = "application/json";
  const r = await fetch(base + path, { method, headers,
    body: body === undefined ? undefined
      : typeof body === "string" ? body : JSON.stringify(body) });
  let json = null;
  try { json = await r.json(); } catch { /* non-json */ }
  return [r.status, json, r.headers];
}

describe("service http", () => {
  test("auth rejection and ok", async () => {
    expect((await req("/archive/health"))[0]).toBe(401);
    expect((await req("/archive/health", { token: "wrong" }))[0]).toBe(401);
    const [code, body, headers] = await req("/archive/health", { token: TOKEN });
    expect(code).toBe(200);
    expect(body.count).toBe(2); // tail import at boot
    expect(body.fts5).toBe(true);
    expect(headers.get("cache-control")).toBe("no-store");
    expect(headers.get("content-type")).toContain("application/json");
  });
  test("search + history", async () => {
    let [code, body] = await req("/archive/search?q=banana", { token: TOKEN });
    expect(code).toBe(200);
    expect(body.results[0].text).toBe("secret banana");
    [code, body] = await req("/archive/history?channel=%23tcpdirect", { token: TOKEN });
    expect(body.messages.length).toBe(2);
    expect(body.has_more).toBe(false);
    expect((await req("/archive/nope", { token: TOKEN }))[0]).toBe(404);
    expect((await req("/archive/nope"))[0]).toBe(401);
    expect((await req("/archive/history", { token: TOKEN }))[0]).toBe(400);
    expect((await req("/archive/search", { token: TOKEN }))[0]).toBe(400);
    expect((await req("/archive/search?q=x&limit=abc", { token: TOKEN }))[0]).toBe(400);
    expect((await req("/archive/history?channel=%23tcpdirect&before_ts=abc",
      { token: TOKEN }))[0]).toBe(400);
    expect((await req("/archive/health/", { token: TOKEN }))[0]).toBe(200);
  });
  test("post predicate search", async () => {
    let [code, body] = await req("/archive/search", { token: TOKEN,
      method: "POST", body: { predicate: { text_word: "banana" } } });
    expect(code).toBe(200);
    expect(body.results.length).toBe(1);
    [code, body] = await req("/archive/search", { token: TOKEN,
      method: "POST", body: { q: "banana" } });
    expect(body.results.length).toBe(1);
    [code, body] = await req("/archive/search", { token: TOKEN,
      method: "POST", body: { predicate: { regex: ".*" } } });
    expect(code).toBe(400);
    expect(body.error).toContain("unknown predicate field");
    expect((await req("/archive/search", { token: TOKEN, method: "POST",
      body: {} }))[0]).toBe(400);
    expect((await req("/archive/search", { token: TOKEN, method: "POST",
      body: "not json" }))[0]).toBe(400);
    expect((await req("/archive/search", { token: TOKEN, method: "POST",
      body: [1, 2] }))[0]).toBe(400);
    expect((await req("/archive/history", { token: TOKEN, method: "POST",
      body: {} }))[0]).toBe(404);
    expect((await req("/archive/search", { method: "POST", body: {} }))[0]).toBe(401);
  });
  test("other methods 501 before auth", async () => {
    expect((await req("/archive/health", { method: "PUT" }))[0]).toBe(501);
    expect((await req("/archive/health", { method: "DELETE", token: TOKEN }))[0]).toBe(501);
  });
  test("tail picks up appended log lines", async () => {
    appendFileSync(join(dir, "logs", "irc-2026-12-01.ndjson"),
      JSON.stringify({ id: "id-3", ts: 1002, type: "privmsg",
        channel: "#tcpdirect", nick: "sad", text: "third banana" }) + "\n");
    const deadline = Date.now() + 5000;
    let count = 0;
    while (Date.now() < deadline) {
      const [, body] = await req("/archive/health", { token: TOKEN });
      count = body.count;
      if (count === 3) break;
      await Bun.sleep(200);
    }
    expect(count).toBe(3);
  });
});
