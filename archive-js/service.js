#!/usr/bin/env bun
// Hardchats archive query service (bun, no deps).
// javascript port of archive_service.py (2026-12-31 python->js);
// python unit + source kept as rollback. Serves the SQLite archive
// built from the daemon's NDJSON logs; a tail timer re-scans logs/
// every ARCHIVE_TAIL_SEC (default 5s), offset tracking makes that
// nearly free.
//
// Endpoints (all require `Authorization: Bearer <ARCHIVE_TOKEN>`):
//   GET /archive/history?channel=<chan>&before_ts=<float>&limit=<n<=200>
//   GET /archive/search?q=<text>&channel=<optional>&limit=<n<=100>&before_ts=<float>
//   POST /archive/search {predicate:{...}, channel?, before_ts?, limit?}
//   GET /archive/health -> {ok, count, oldest_ts, newest_ts, fts5}
//
// Env: ARCHIVE_TOKEN (required), ARCHIVE_DB (default archive/archive.db),
// ARCHIVE_LOG_DIR (default logs), ARCHIVE_PORT (default 8014),
// ARCHIVE_TAIL_SEC (default 5). Binds 127.0.0.1 only; caddy fronts it.
// On ec2 the unit sits behind archive.socket/proxy (8014 -> 18014,
// idle exit 600s); ARCHIVE_PORT comes from the socket drop-in.

import { timingSafeEqual } from "node:crypto";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import * as archiveIndex from "./archive_index.js";
import { PredicateError } from "./predicate.js";

// repo root (parent of archive-js/), mirroring archive_service.py's BASE
const BASE = dirname(dirname(fileURLToPath(import.meta.url)));
const DB_PATH = process.env.ARCHIVE_DB || join(BASE, "archive", "archive.db");
const LOG_DIR = process.env.ARCHIVE_LOG_DIR || join(BASE, "logs");
const PORT = parsePyInt(process.env.ARCHIVE_PORT ?? "8014");
const TAIL_SEC = parsePyFloat(process.env.ARCHIVE_TAIL_SEC ?? "5");
const TOKEN = process.env.ARCHIVE_TOKEN || "";

function log(...args) {
  console.log(new Date().toISOString(), "archive_service", ...args);
}

// python int()/float() on env + params: underscores between digits,
// surrounding whitespace, signs; anything else is a ValueError.
export function parsePyInt(raw) {
  if (typeof raw === "number") return Math.trunc(raw);
  if (typeof raw === "boolean") return raw ? 1 : 0;
  if (typeof raw !== "string") throw new ValueError(`invalid int: ${raw}`);
  const s = String(raw).trim().replace(/(?<=\d)_(?=\d)/g, "");
  if (!/^[+-]?\d+$/.test(s)) throw new ValueError(`invalid int: ${raw}`);
  return Number(s);
}
export function parsePyFloat(raw) {
  if (typeof raw === "number") return raw;
  if (typeof raw === "boolean") return raw ? 1 : 0;
  if (typeof raw !== "string") throw new ValueError(`invalid float: ${raw}`);
  const s = String(raw).trim().replace(/(?<=\d)_(?=\d)/g, "");
  if (/^[+-]?(inf(inity)?)$/i.test(s))
    return s.startsWith("-") ? -Infinity : Infinity;
  if (/^[+-]?nan$/i.test(s)) return NaN;
  if (!/^[+-]?(\d+\.?\d*|\.\d+)([eE][+-]?\d+)?$/.test(s))
    throw new ValueError(`invalid float: ${raw}`);
  return Number(s);
}
class ValueError extends Error {}

function tailOnce() {
  try {
    const db = archiveIndex.connect(DB_PATH);
    try {
      const stats = archiveIndex.importLogDir(db, LOG_DIR);
      if (stats.inserted) log("tail import:", JSON.stringify(stats));
    } finally { db.close(); }
  } catch (exc) {
    console.error("tail import failed:", exc.message);
  }
}

function send(code, payload) {
  return new Response(JSON.stringify(payload), {
    status: code,
    headers: {
      "Content-Type": "application/json",
      "Cache-Control": "no-store",
      Server: "bownser-archive/1.0",
    },
  });
}

function authed(req) {
  const header = req.headers.get("authorization") || "";
  const sp = header.indexOf(" ");
  const scheme = sp < 0 ? header : header.slice(0, sp);
  const presented = sp < 0 ? "" : header.slice(sp + 1).trim();
  if (scheme.toLowerCase() !== "bearer" || !TOKEN) return false;
  const a = Buffer.from(presented);
  const b = Buffer.from(TOKEN);
  return a.length === b.length && timingSafeEqual(a, b);
}

function floatParam(qs, name) {
  const raw = qs.get(name);
  if (raw === null || raw === "") return null;
  return parsePyFloat(raw);
}
function intParam(qs, name, dflt) {
  const raw = qs.get(name);
  if (raw === null || raw === "") return dflt;
  return parsePyInt(raw);
}

function handleGet(url) {
  const qs = url.searchParams;
  try {
    const db = archiveIndex.connect(DB_PATH);
    try {
      const path = url.pathname.replace(/\/+$/, "") || "/";
      if (path === "/archive/health")
        return send(200, { ok: true, ...archiveIndex.health(db) });
      if (path === "/archive/history") {
        const channel = qs.get("channel") ?? "";
        if (!channel)
          return send(400, { ok: false, error: "channel required" });
        const result = archiveIndex.history(
          db, channel, floatParam(qs, "before_ts"), intParam(qs, "limit", 100));
        return send(200, { ok: true, ...result });
      }
      if (path === "/archive/search") {
        const q = (qs.get("q") ?? "").trim();
        if (!q) return send(400, { ok: false, error: "q required" });
        const result = archiveIndex.search(
          db, q, qs.get("channel") || null,
          floatParam(qs, "before_ts"), intParam(qs, "limit", 50));
        return send(200, { ok: true, ...result });
      }
      return send(404, { ok: false, error: "not found" });
    } finally { db.close(); }
  } catch (exc) {
    if (exc instanceof ValueError)
      return send(400, { ok: false, error: "bad numeric parameter" });
    console.error("request failed:", exc.message);
    return send(500, { ok: false, error: "internal" });
  }
}

async function handlePost(req, url) {
  const path = url.pathname.replace(/\/+$/, "") || "/";
  if (path !== "/archive/search")
    return send(404, { ok: false, error: "not found" });
  let length = 0;
  try { length = parsePyInt(req.headers.get("content-length") || "0"); }
  catch { length = 0; }
  if (length <= 0 || length > 65536)
    return send(400, { ok: false, error: "bad body size" });
  try {
    const text = await req.text();
    let body;
    try { body = JSON.parse(text); }
    catch { throw new ValueError("bad json"); }
    if (!body || typeof body !== "object" || Array.isArray(body))
      throw new ValueError("body must be an object");
    // python truthiness: [] / {} / "" / 0 are falsy
    const pyTruthy = (v) =>
      !(v === null || v === undefined || v === false || v === 0 || v === "" ||
        (Array.isArray(v) && !v.length) ||
        (typeof v === "object" && !Array.isArray(v) && !Object.keys(v).length));
    let predicate = pyTruthy(body.predicate) ? body.predicate : {};
    if (pyTruthy(body.q)) {
      if (typeof predicate !== "object" || Array.isArray(predicate))
        throw new ValueError("predicate must be an object to merge q");
      predicate = { ...predicate, q: body.q };
    }
    if (!pyTruthy(predicate))
      return send(400, { ok: false, error: "predicate required" });
    const db = archiveIndex.connect(DB_PATH);
    let result;
    try {
      result = archiveIndex.searchPredicate(
        db, predicate, pyTruthy(body.channel) ? body.channel : null,
        body.before_ts !== null && body.before_ts !== undefined
          ? parsePyFloat(body.before_ts) : null,
        parsePyInt(pyTruthy(body.limit) ? body.limit : 50));
    } finally { db.close(); }
    return send(200, { ok: true, ...result });
  } catch (exc) {
    if (exc instanceof PredicateError)
      return send(400, { ok: false, error: exc.message });
    if (exc instanceof ValueError)
      return send(400, { ok: false, error: "bad request body" });
    console.error("request failed:", exc.message);
    return send(500, { ok: false, error: "internal" });
  }
}

export function makeServer(port = PORT) {
  return Bun.serve({
    hostname: "127.0.0.1",
    port,
    async fetch(req) {
      const url = new URL(req.url);
      // python BaseHTTPRequestHandler: unimplemented methods 501,
      // before any auth check
      if (req.method !== "GET" && req.method !== "POST")
        return new Response("501 Unsupported method", {
          status: 501, headers: { Server: "bownser-archive/1.0" } });
      if (!authed(req))
        return send(401, { ok: false, error: "unauthorized" });
      return req.method === "GET" ? handleGet(url) : handlePost(req, url);
    },
  });
}

if (import.meta.main) {
  if (!TOKEN) {
    console.error("ARCHIVE_TOKEN env is required (see archive.env)");
    process.exit(1);
  }
  tailOnce();
  setInterval(tailOnce, TAIL_SEC * 1000);
  const server = makeServer();
  log(`archive service on 127.0.0.1:${server.port} db=${DB_PATH} logs=${LOG_DIR}`);
}
