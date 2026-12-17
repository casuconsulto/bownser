"""Structured predicate search: schema, validation, query builder.

Oz, 2026-12-16: daemon search accepts fields as data, compiled
daemon-side before limit/pagination. This module is the shared
schema + the orm-style chaining builder clients use to produce
the predicate object. Spec: go/PREDICATE-SEARCH.md.

Validation is identical at every layer (builder here, go daemon,
archive service): unknown fields reject, caps enforced, values
are data only.
"""

from typing import Any, Dict, List

LIST_FIELDS = {
    "types": 16,
    "types_exclude": 16,
    "nick_in": 32,
    "nick_not_in": 32,
    "channels": 32,
}
STRING_FIELDS = {"q": 512, "text_contains": 512, "text_word": 128}
NUMBER_FIELDS = {"since_ts", "until_ts"}
FIELDS = set(LIST_FIELDS) | set(STRING_FIELDS) | NUMBER_FIELDS


class PredicateError(ValueError):
    pass


def validate(pred: Any) -> Dict[str, Any]:
    """Validate a predicate dict; return a normalized copy.

    Raises PredicateError on unknown fields, wrong types, or cap
    violations. Empty dict is valid here (callers decide whether
    an empty predicate plus no q is an error).
    """
    if pred is None:
        return {}
    if not isinstance(pred, dict):
        raise PredicateError("predicate must be an object")
    unknown = set(pred) - FIELDS
    if unknown:
        raise PredicateError(
            "unknown predicate field(s): %s" % ", ".join(sorted(unknown)))
    out: Dict[str, Any] = {}
    for field, cap in LIST_FIELDS.items():
        if field not in pred or pred[field] is None:
            continue
        value = pred[field]
        if not isinstance(value, (list, tuple)):
            raise PredicateError("%s must be a list of strings" % field)
        if len(value) > cap:
            raise PredicateError("%s capped at %d entries" % (field, cap))
        items: List[str] = []
        for item in value:
            if not isinstance(item, str) or not item.strip():
                raise PredicateError("%s entries must be non-empty strings"
                                     % field)
            if len(item) > 128:
                raise PredicateError("%s entry over 128 chars" % field)
            items.append(item)
        if items:
            out[field] = items
    for field, cap in STRING_FIELDS.items():
        if field not in pred or pred[field] is None:
            continue
        value = pred[field]
        if not isinstance(value, str):
            raise PredicateError("%s must be a string" % field)
        if len(value) > cap:
            raise PredicateError("%s capped at %d chars" % (field, cap))
        if value.strip():
            out[field] = value
    for field in NUMBER_FIELDS:
        if field not in pred or pred[field] is None:
            continue
        value = pred[field]
        if isinstance(value, bool) or not isinstance(value, (int, float)):
            raise PredicateError("%s must be a number" % field)
        if value < 0:
            raise PredicateError("%s must be >= 0" % field)
        out[field] = float(value)
    if ("since_ts" in out and "until_ts" in out
            and out["since_ts"] > out["until_ts"]):
        raise PredicateError("since_ts after until_ts")
    return out


class Query:
    """Chaining builder: query().type_in(...).word("oz").build().

    List methods accumulate across calls; scalar methods
    overwrite. build() validates and raises PredicateError on an
    empty predicate.
    """

    def __init__(self) -> None:
        self._pred: Dict[str, Any] = {}

    def _add_list(self, field: str, values) -> "Query":
        flat: List[str] = []
        for v in values:
            if isinstance(v, (list, tuple)):
                flat.extend(v)
            else:
                flat.append(v)
        self._pred.setdefault(field, []).extend(flat)
        return self

    def q(self, text: str) -> "Query":
        self._pred["q"] = text
        return self

    def type_in(self, *types: str) -> "Query":
        return self._add_list("types", types)

    def type_not_in(self, *types: str) -> "Query":
        return self._add_list("types_exclude", types)

    def nick_in(self, *nicks: str) -> "Query":
        return self._add_list("nick_in", nicks)

    def nick_not_in(self, *nicks: str) -> "Query":
        return self._add_list("nick_not_in", nicks)

    def channel_in(self, *channels: str) -> "Query":
        return self._add_list("channels", channels)

    def contains(self, text: str) -> "Query":
        self._pred["text_contains"] = text
        return self

    def word(self, term: str) -> "Query":
        self._pred["text_word"] = term
        return self

    def since(self, ts: float) -> "Query":
        self._pred["since_ts"] = ts
        return self

    def until(self, ts: float) -> "Query":
        self._pred["until_ts"] = ts
        return self

    def build(self) -> Dict[str, Any]:
        pred = validate(self._pred)
        if not pred:
            raise PredicateError("empty predicate")
        return pred


def query() -> Query:
    return Query()
