"""Tiny logistic-regression shadow classifier for ansi-art bursts.

Shadow mode only: this module scores bursts and records how its verdict
compares with the rule classifier in ``ansi_filter``. It never decides
what the daemon emits. Promotion from shadow to voting is a separate,
evidence-based call; until then the rules remain the only authority.

Inference is deliberately boring: hand-shaped burst features (mirroring
what the rules look at), standardized with training means/scales, one
dot product, one sigmoid. No third-party dependencies in the daemon.
Weights live in ``art_model_weights.json`` beside this file and are
produced by ``tools/train_art_model.py``.
"""

from __future__ import annotations

import json
import math
import re
import threading
import time
from collections import Counter
from pathlib import Path
from typing import Dict, Iterable, List, Mapping, Optional, Sequence

from .ansi_filter import (
    BLOCK_CHARS,
    CHAR_RUN,
    MIRC_COLOR,
    MIRC_CTRL,
    VOWEL,
    WORDLIKE,
    strip_irc,
)

# Feature order is part of the weights-file contract. Append new
# features and retrain; never reorder in place.
FEATURE_NAMES = [
    "line_count_log",
    "nonempty_ratio",
    "width_mean_log",
    "width_max_log",
    "width_cv",
    "width_range_ratio",
    "total_chars_log",
    "alpha_ratio",
    "digit_ratio",
    "space_ratio",
    "symbol_ratio",
    "block_ratio",
    "box_ratio",
    "other_ratio",
    "dominant_char_ratio",
    "mean_line_dominant_ratio",
    "repetition_line_ratio",
    "repeated_char_ink_ratio",
    "repetition_width_cv",
    "entropy_bits",
    "unique_char_ratio",
    "color_codes_per_line_log",
    "formatting_codes_per_line_log",
    "run_char_fraction",
    "run_line_ratio",
    "max_run_log",
    "wordlike_token_ratio",
    "tokens_per_line_log",
    "avg_token_len_log",
    "leading_space_ratio",
    "leading_space_line_ratio",
    "empty_ratio",
]

_BOX_CHARS = re.compile(r"[\u2500-\u257f]")
_BLOCK_ONLY = re.compile(r"[\u2580-\u259f\u25a0-\u25ff]")
_DEFAULT_WEIGHTS = Path(__file__).with_name("art_model_weights.json")


def _safe_div(num: float, den: float) -> float:
    return num / den if den else 0.0


def extract_features(lines: Sequence[str]) -> Dict[str, float]:
    """Return the ordered feature dict for one burst.

    Most features are ratios in [0, 1]; size features are log1p-scaled
    so a 400-column mIRC piece and a 27-column g-row live in the same
    numeric neighborhood. IRC color/control codes are counted as
    features, then stripped before shape features are measured, the
    same way the rules see the text.
    """
    raw_lines = ["" if line is None else str(line) for line in lines]
    total_lines = len(raw_lines)
    clean_lines = [strip_irc(line).rstrip("\r\n") for line in raw_lines]
    nonempty = [line for line in clean_lines if line.strip()]
    nonempty_count = len(nonempty)

    widths = [len(line) for line in nonempty]
    width_mean = _safe_div(sum(widths), len(widths))
    width_var = _safe_div(
        sum((w - width_mean) ** 2 for w in widths), len(widths)
    )
    width_std = math.sqrt(width_var)
    width_max = max(widths) if widths else 0
    width_min = min(widths) if widths else 0

    joined = "\n".join(clean_lines)
    total_chars = len(joined)
    nonspace = [c for c in joined if not c.isspace()]
    nonspace_count = len(nonspace)

    alpha = sum(c.isascii() and c.isalpha() for c in joined)
    digit = sum(c.isascii() and c.isdigit() for c in joined)
    spaces = sum(c.isspace() for c in joined)
    block = len(_BLOCK_ONLY.findall(joined))
    box = len(_BOX_CHARS.findall(joined))
    symbol = sum(
        c.isascii() and not c.isalnum() and not c.isspace() for c in joined
    )
    other = max(0, total_chars - alpha - digit - spaces - block - box - symbol)

    counts = Counter(nonspace)
    dominant = max(counts.values()) if counts else 0
    entropy = 0.0
    if nonspace_count:
        for count in counts.values():
            p = count / nonspace_count
            entropy -= p * math.log2(p)

    line_dominant_ratios = []
    repetition_lines = 0
    repetition_ink = 0
    run_lines = 0
    run_chars = 0
    max_run = 0
    leading_space_chars = 0
    tokens = 0
    wordlike = 0
    token_chars = 0

    for line in nonempty:
        ink = [c for c in line if not c.isspace()]
        if ink:
            line_counts = Counter(ink)
            ratio = max(line_counts.values()) / len(ink)
            line_dominant_ratios.append(ratio)
            if ratio >= 0.9:
                repetition_lines += 1
                repetition_ink += len(ink)
        if CHAR_RUN.search(line):
            run_lines += 1
        run = 1
        for prev, cur in zip(line, line[1:]):
            if cur == prev:
                run += 1
            else:
                if run >= 3 and not prev.isspace():
                    run_chars += run
                max_run = max(max_run, run)
                run = 1
        if line:
            if run >= 3 and not line[-1].isspace():
                run_chars += run
            max_run = max(max_run, run)
        leading_space_chars += len(line) - len(line.lstrip(" "))
        for tok in line.split():
            tokens += 1
            token_chars += len(tok)
            if WORDLIKE.match(tok) and VOWEL.search(tok):
                wordlike += 1

    color_codes = sum(len(MIRC_COLOR.findall(line)) for line in raw_lines)
    ctrl_codes = sum(len(MIRC_CTRL.findall(line)) for line in raw_lines)
    leading_space_lines = sum(1 for line in nonempty if line[:1] == " ")

    values = {
        "line_count_log": math.log1p(total_lines),
        "nonempty_ratio": _safe_div(nonempty_count, total_lines),
        "width_mean_log": math.log1p(width_mean),
        "width_max_log": math.log1p(width_max),
        "width_cv": _safe_div(width_std, width_mean + 1.0),
        "width_range_ratio": _safe_div(width_max - width_min, width_max + 1.0),
        "total_chars_log": math.log1p(total_chars),
        "alpha_ratio": _safe_div(alpha, total_chars),
        "digit_ratio": _safe_div(digit, total_chars),
        "space_ratio": _safe_div(spaces, total_chars),
        "symbol_ratio": _safe_div(symbol, total_chars),
        "block_ratio": _safe_div(block, total_chars),
        "box_ratio": _safe_div(box, total_chars),
        "other_ratio": _safe_div(other, total_chars),
        "dominant_char_ratio": _safe_div(dominant, nonspace_count),
        "mean_line_dominant_ratio": _safe_div(
            sum(line_dominant_ratios), len(line_dominant_ratios)
        ),
        "repetition_line_ratio": _safe_div(repetition_lines, nonempty_count),
        "repeated_char_ink_ratio": _safe_div(repetition_ink, nonspace_count),
        # Interaction: repeated-char art often has wild width variance
        # (27-wide rows beside a lone char); plain width_cv alone
        # reads that as chat-like irregularity.
        "repetition_width_cv": _safe_div(repetition_lines, nonempty_count)
        * _safe_div(width_std, width_mean + 1.0),
        "entropy_bits": entropy,
        "unique_char_ratio": _safe_div(len(counts), math.sqrt(nonspace_count) + 1.0),
        "color_codes_per_line_log": math.log1p(
            _safe_div(color_codes, max(total_lines, 1))
        ),
        "formatting_codes_per_line_log": math.log1p(
            _safe_div(color_codes + ctrl_codes, max(total_lines, 1))
        ),
        "run_char_fraction": _safe_div(run_chars, nonspace_count),
        "run_line_ratio": _safe_div(run_lines, nonempty_count),
        "max_run_log": math.log1p(max_run),
        "wordlike_token_ratio": _safe_div(wordlike, tokens),
        "tokens_per_line_log": math.log1p(_safe_div(tokens, max(nonempty_count, 1))),
        "avg_token_len_log": math.log1p(_safe_div(token_chars, tokens)),
        "leading_space_ratio": _safe_div(leading_space_chars, total_chars),
        "leading_space_line_ratio": _safe_div(
            leading_space_lines, nonempty_count
        ),
        "empty_ratio": _safe_div(total_lines - nonempty_count, total_lines),
    }
    # Rebuild in contract order; missing/extra keys are bugs, not data.
    return {name: float(values[name]) for name in FEATURE_NAMES}


def feature_vector(lines: Sequence[str]) -> List[float]:
    features = extract_features(lines)
    return [features[name] for name in FEATURE_NAMES]


class ArtModel:
    """Logistic regression over FEATURE_NAMES, loaded from JSON."""

    def __init__(
        self,
        *,
        threshold: float,
        intercept: float,
        means: Sequence[float],
        scales: Sequence[float],
        weights: Sequence[float],
        metadata: Optional[Mapping] = None,
    ):
        if not (len(means) == len(scales) == len(weights) == len(FEATURE_NAMES)):
            raise ValueError("art model weights do not match feature spec")
        self.threshold = float(threshold)
        self.intercept = float(intercept)
        self.means = [float(v) for v in means]
        self.scales = [float(v) if float(v) != 0 else 1.0 for v in scales]
        self.weights = [float(v) for v in weights]
        self.metadata = dict(metadata or {})

    @classmethod
    def from_dict(cls, data: Mapping) -> "ArtModel":
        names = list(data.get("feature_names") or [])
        if names != FEATURE_NAMES:
            raise ValueError("art model feature_names mismatch")
        return cls(
            threshold=data["threshold"],
            intercept=data["intercept"],
            means=data["means"],
            scales=data["scales"],
            weights=data["weights"],
            metadata=data.get("metadata") or {},
        )

    @classmethod
    def from_path(cls, path: Path | str) -> "ArtModel":
        with open(path, "r", encoding="utf-8") as f:
            return cls.from_dict(json.load(f))

    def score_features(self, features: Mapping[str, float]) -> float:
        z = self.intercept
        for name, mean, scale, weight in zip(
            FEATURE_NAMES, self.means, self.scales, self.weights
        ):
            standardized = (float(features[name]) - mean) / scale
            # Clip out-of-distribution bursts (emoji boards, reset-code
            # floods) so one alien feature cannot saturate the score.
            standardized = max(-6.0, min(6.0, standardized))
            z += weight * standardized
        # Numerically stable sigmoid.
        if z >= 0:
            return 1.0 / (1.0 + math.exp(-z))
        exp_z = math.exp(z)
        return exp_z / (1.0 + exp_z)

    def score(self, lines: Sequence[str]) -> float:
        return self.score_features(extract_features(lines))

    def verdict(self, lines: Sequence[str]) -> tuple[float, bool]:
        score = self.score(lines)
        return score, score >= self.threshold


def load_default_model() -> ArtModel:
    return ArtModel.from_path(_DEFAULT_WEIGHTS)


class ShadowLogger:
    """Append-only JSONL shadow log with one-generation rotation.

    The log is evidence for a future promotion decision, not an
    archive: when it would exceed ``max_bytes`` the current file is
    renamed to ``<path>.1`` (replacing the previous generation) and a
    fresh file starts. Worst-case disk is therefore ~2x the cap.
    """

    def __init__(self, path: Path | str, max_bytes: int = 10 * 1024 * 1024):
        self.path = Path(path)
        self.max_bytes = max(1024, int(max_bytes))
        self._lock = threading.Lock()

    def write(self, record: Mapping) -> None:
        line = json.dumps(record, ensure_ascii=False, separators=(",", ":")) + "\n"
        encoded = line.encode("utf-8")
        if len(encoded) > self.max_bytes:
            # A single record must never defeat the cap. Lines are
            # already capped by the caller; this is belt-and-suspenders
            # for pathological records.
            record = dict(record)
            record["lines"] = []
            record["lines_omitted_for_size"] = True
            line = json.dumps(record, ensure_ascii=False, separators=(",", ":")) + "\n"
            encoded = line.encode("utf-8")
        with self._lock:
            self.path.parent.mkdir(parents=True, exist_ok=True)
            try:
                current = self.path.stat().st_size
            except FileNotFoundError:
                current = 0
            if current and current + len(encoded) > self.max_bytes:
                rotated = Path(str(self.path) + ".1")
                try:
                    rotated.unlink()
                except FileNotFoundError:
                    pass
                self.path.replace(rotated)
            with open(self.path, "ab") as f:
                f.write(encoded)


def shadow_record(
    *,
    channel: str,
    nick: str,
    lines: Sequence[str],
    rule_is_art: bool,
    rule_reason: str,
    rule_confidence: float,
    model_score: float,
    model_threshold: float,
    ts: Optional[float] = None,
) -> Dict:
    model_is_art = model_score >= model_threshold
    return {
        "ts": time.time() if ts is None else ts,
        "channel": channel,
        "nick": nick,
        "rule_is_art": bool(rule_is_art),
        "rule_reason": rule_reason,
        "rule_confidence": float(rule_confidence),
        "model_score": float(model_score),
        "model_threshold": float(model_threshold),
        "model_is_art": bool(model_is_art),
        "agree": bool(model_is_art == bool(rule_is_art)),
        "lines": list(lines),
    }
