// Structured predicate search: schema + validation.
// javascript/bun port of bouncer/predicate.py (2026-12-31 python->js).
// Validation identical to python/go daemon: unknown fields reject,
// caps enforced, values are data only. Spec: go/PREDICATE-SEARCH.md.

export const LIST_FIELDS = {
  types: 16,
  types_exclude: 16,
  nick_in: 32,
  nick_not_in: 32,
  channels: 32,
};
export const STRING_FIELDS = { q: 512, text_contains: 512, text_word: 128 };
export const NUMBER_FIELDS = ["since_ts", "until_ts"];
const FIELDS = new Set([
  ...Object.keys(LIST_FIELDS),
  ...Object.keys(STRING_FIELDS),
  ...NUMBER_FIELDS,
]);

export class PredicateError extends Error {}

const charLen = (s) => [...s].length; // python len() counts code points

export function validate(pred) {
  if (pred === null || pred === undefined) return {};
  if (typeof pred !== "object" || Array.isArray(pred))
    throw new PredicateError("predicate must be an object");
  const unknown = Object.keys(pred).filter((k) => !FIELDS.has(k)).sort();
  if (unknown.length)
    throw new PredicateError(
      `unknown predicate field(s): ${unknown.join(", ")}`);
  const out = {};
  for (const [field, cap] of Object.entries(LIST_FIELDS)) {
    if (!(field in pred) || pred[field] === null || pred[field] === undefined)
      continue;
    const value = pred[field];
    if (!Array.isArray(value))
      throw new PredicateError(`${field} must be a list of strings`);
    if (value.length > cap)
      throw new PredicateError(`${field} capped at ${cap} entries`);
    const items = [];
    for (const item of value) {
      if (typeof item !== "string" || !item.trim())
        throw new PredicateError(`${field} entries must be non-empty strings`);
      if (charLen(item) > 128)
        throw new PredicateError(`${field} entry over 128 chars`);
      items.push(item);
    }
    if (items.length) out[field] = items;
  }
  for (const [field, cap] of Object.entries(STRING_FIELDS)) {
    if (!(field in pred) || pred[field] === null || pred[field] === undefined)
      continue;
    const value = pred[field];
    if (typeof value !== "string")
      throw new PredicateError(`${field} must be a string`);
    if (charLen(value) > cap)
      throw new PredicateError(`${field} capped at ${cap} chars`);
    if (value.trim()) out[field] = value;
  }
  for (const field of NUMBER_FIELDS) {
    if (!(field in pred) || pred[field] === null || pred[field] === undefined)
      continue;
    const value = pred[field];
    if (typeof value !== "number") // bool is not a number in js; python rejects it too
      throw new PredicateError(`${field} must be a number`);
    if (value < 0)
      throw new PredicateError(`${field} must be >= 0`);
    out[field] = value;
  }
  if ("since_ts" in out && "until_ts" in out && out.since_ts > out.until_ts)
    throw new PredicateError("since_ts after until_ts");
  return out;
}

// Chaining builder, mirroring bouncer.predicate.Query.
export class Query {
  constructor() { this._pred = {}; }
  _addList(field, values) {
    const flat = [];
    for (const v of values) {
      if (Array.isArray(v)) flat.push(...v);
      else flat.push(v);
    }
    (this._pred[field] ??= []).push(...flat);
    return this;
  }
  q(text) { this._pred.q = text; return this; }
  typeIn(...types) { return this._addList("types", types); }
  typeNotIn(...types) { return this._addList("types_exclude", types); }
  nickIn(...nicks) { return this._addList("nick_in", nicks); }
  nickNotIn(...nicks) { return this._addList("nick_not_in", nicks); }
  channelIn(...channels) { return this._addList("channels", channels); }
  contains(text) { this._pred.text_contains = text; return this; }
  word(term) { this._pred.text_word = term; return this; }
  since(ts) { this._pred.since_ts = ts; return this; }
  until(ts) { this._pred.until_ts = ts; return this; }
  build() {
    const pred = validate(this._pred);
    if (!Object.keys(pred).length) throw new PredicateError("empty predicate");
    return pred;
  }
}

export function query() { return new Query(); }
