#!/usr/bin/env python3
"""Train the shadow ansi-art burst classifier.

Data provenance (deliberately explicit, because labels are the model):

* positives: windows/crops of pieces from tcpbot's art library
  (``etc/art.sqlite3``, zlib-compressed mIRC art). These are real art,
  transformed into channel-like bursts: contiguous line windows,
  occasional horizontal crops, occasional color-stripped copies.
* negatives: bursts reconstructed from bouncer ndjson logs with the
  daemon's 1.5s same-nick rule that the current rule classifier calls
  normal text. These are *assumed* chat. Some are surely missed art;
  that label noise is why the model starts in shadow mode and why
  held-out metrics below are not ground truth.
* evaluation/disagreement mining: every reconstructed scrollback
  burst, scored against the current rules.

Raw chat/art datasets are inputs, never committed. This script writes
only weights JSON (code + weights + feature spec live in git).

Usage on a machine that can read the art db and logs:

    python3 tools/train_art_model.py \
        --art-db /srv/projects/tcpbot/etc/art.sqlite3 \
        --log-dir logs \
        --export-dataset /tmp/art-shadow-dataset.jsonl \
        --export-bursts /tmp/art-shadow-bursts.jsonl

Then train anywhere (numpy required for training only; daemon
inference is pure python):

    python3 tools/train_art_model.py \
        --dataset /tmp/art-shadow-dataset.jsonl \
        --bursts /tmp/art-shadow-bursts.jsonl \
        --out bouncer/art_model_weights.json \
        --report /tmp/art-shadow-report.json
"""

from __future__ import annotations

import argparse
import glob
import json
import math
import random
import sqlite3
import sys
import zlib
from collections import Counter, defaultdict
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from bouncer.ansi_filter import classify_burst, strip_irc  # noqa: E402
from bouncer.art_model import FEATURE_NAMES, extract_features  # noqa: E402

SEED = 20261213
WINDOW_LENGTHS = (
    [1] * 25 + [2] * 15 + [3] * 10 + [4, 5, 6] * 4
    + list(range(7, 16)) * 2 + list(range(16, 41))
)


def art_variants(lines, rng):
    """Yield 1-2 channel-like bursts from one art piece."""
    lines = [line.rstrip("\r")[:450] for line in lines]
    lines = [line for line in lines if line.strip()] or lines
    if not lines:
        return
    for variant in range(2):
        length = min(len(lines), rng.choice(WINDOW_LENGTHS))
        start = rng.randrange(0, len(lines) - length + 1)
        window = list(lines[start:start + length])
        # Second variant: make it look like other ways art arrives —
        # plain-ascii (colors stripped) or a narrower crop.
        if variant == 1:
            roll = rng.random()
            max_width = max((len(strip_irc(l)) for l in window), default=0)
            if roll < 0.35:
                window = [strip_irc(l) for l in window]
            elif roll < 0.55:
                # Channel art often carries reset/bold codes the art
                # library rarely stores; teach formatting as formatting.
                window = [
                    "".join(
                        ch + ("\x0f" if ch == " " and rng.random() < 0.25 else "")
                        for ch in line
                    )
                    for line in window
                ]
            elif max_width > 40:
                crop_width = rng.randint(20, min(100, max_width))
                left = rng.randrange(0, max_width - crop_width + 1)
                window = [
                    strip_irc(l)[left:left + crop_width].rstrip()
                    for l in window
                ]
            else:
                continue
        if any(l.strip() for l in window):
            yield window


def load_positives(art_db: str, pieces: int, rng: random.Random):
    conn = sqlite3.connect(f"file:{art_db}?mode=ro", uri=True)
    blob_ids = [r[0] for r in conn.execute(
        "select distinct blob_id from art where blob_id is not null"
    )]
    rng.shuffle(blob_ids)
    wanted = blob_ids[:pieces]
    records = []
    used = 0
    for blob_id in wanted:
        row = conn.execute(
            "select content from blobs where blob_id=?", (blob_id,)
        ).fetchone()
        if not row:
            continue
        try:
            text = zlib.decompress(row[0]).decode("utf-8", "replace")
        except Exception:
            continue
        variants = list(art_variants(text.splitlines(), rng))
        if not variants:
            continue
        used += 1
        for window in variants:
            records.append({
                "label": 1,
                "source": "art-db",
                "source_id": f"blob:{blob_id}",
                "lines": window,
            })
    return records, {"art_pieces_sampled": used, "art_variants": len(records)}


def reconstruct_bursts(log_dir: str, window_sec: float = 1.5):
    by_key = defaultdict(list)
    for path in sorted(glob.glob(str(Path(log_dir) / "irc-*.ndjson"))):
        with open(path, encoding="utf-8", errors="ignore") as f:
            for line in f:
                try:
                    ev = json.loads(line)
                except Exception:
                    continue
                if ev.get("is_art"):
                    continue  # summary event; raw lines are also logged
                if ev.get("type") not in ("privmsg", "notice", "action"):
                    continue
                if not ev.get("channel") or not ev.get("nick"):
                    continue
                by_key[(ev["channel"], ev["nick"])].append(ev)
    bursts = []
    for (channel, nick), events in by_key.items():
        events.sort(key=lambda e: e.get("ts", 0))
        current, last = [], None
        for ev in events:
            ts = float(ev.get("ts", 0))
            if current and last is not None and ts - last > window_sec:
                bursts.append((channel, nick, current))
                current = []
            current.append(ev)
            last = ts
            if len(current) >= 100:
                bursts.append((channel, nick, current))
                current = []
        if current:
            bursts.append((channel, nick, current))
    bursts.sort(key=lambda b: b[2][0].get("ts", 0))
    return [
        {
            "channel": channel,
            "nick": nick,
            "ts": float(events[0].get("ts", 0)),
            "lines": [str(e.get("text", "")) for e in events],
        }
        for channel, nick, events in bursts
    ]


def synthetic_repeated_char(rng, count=800):
    """Synthetic repeated-character art positives.

    The art library underrepresents plain repeated-char pieces (the
    dec 13 g-rows shape), so generate that family directly: full rows
    beside short rows, dotted rows, diagonals, rectangles. Labeled
    synthetic in provenance; never mixed into held-out claims about
    real art without saying so.
    """
    chars = list("abcdefghijklmnopqrstuvwxyzABCDEFGHIJKLMNOPQRSTUVWXYZ"
                 "#@%&*+=~^/\\|<>xXoO0") + ["█", "▓", "▒", "░", "■"]
    records = []
    for i in range(count):
        ch = rng.choice(chars)
        n = rng.randint(4, 20)
        pattern = rng.randrange(4)
        lines = []
        if pattern == 0:  # full rows + short rows (g-rows shape)
            width = rng.randint(10, 40)
            for _ in range(n):
                roll = rng.random()
                if roll < 0.55:
                    lines.append(ch * width)
                elif roll < 0.8:
                    lines.append(ch * rng.randint(1, 3))
                else:
                    lines.append(" " * rng.randint(1, 4) + ch)
        elif pattern == 1:  # dotted rows
            width = rng.randint(5, 20)
            for _ in range(n):
                indent = " " * rng.randint(0, 6)
                lines.append(indent + " ".join([ch] * width))
        elif pattern == 2:  # diagonal / staircase
            for j in range(n):
                lines.append(" " * (j % 12) + ch * rng.randint(1, 6))
        else:  # rectangle-ish
            width = rng.randint(8, 36)
            for j in range(n):
                if j in (0, n - 1):
                    lines.append(ch * width)
                else:
                    lines.append(ch + " " * max(0, width - 2) + ch)
        records.append({
            "label": 1,
            "source": "synthetic-repeated-char",
            "source_id": f"synthetic:{i}",
            "lines": lines,
        })
    return records


def load_negatives(bursts):
    records = []
    for burst in bursts:
        is_art, _reason, _conf = classify_burst(burst["lines"])
        if is_art or not any(l.strip() for l in burst["lines"]):
            continue
        records.append({
            "label": 0,
            "source": "scrollback-rule-negative",
            "source_id": f"burst:{burst['ts']:.3f}:{burst['nick']}",
            "ts": burst["ts"],
            "nick": burst["nick"],
            "lines": burst["lines"],
        })
    return records


def write_jsonl(path, records):
    with open(path, "w", encoding="utf-8") as f:
        for record in records:
            f.write(json.dumps(record, ensure_ascii=False) + "\n")


def read_jsonl(path):
    with open(path, encoding="utf-8") as f:
        return [json.loads(line) for line in f if line.strip()]


def length_bucket(n):
    if n <= 1:
        return "1"
    if n == 2:
        return "2"
    if n <= 6:
        return "3-6"
    if n <= 15:
        return "7-15"
    return "16+"


def split_dataset(records, rng):
    positives = [r for r in records if r["label"] == 1]
    negatives = sorted(
        (r for r in records if r["label"] == 0),
        key=lambda r: r.get("ts", 0),
    )
    pos_sources = sorted({r["source_id"] for r in positives})
    rng.shuffle(pos_sources)
    held_sources = set(pos_sources[:max(1, int(0.2 * len(pos_sources)))])
    train = [r for r in positives if r["source_id"] not in held_sources]
    held = [r for r in positives if r["source_id"] in held_sources]
    cut = int(0.8 * len(negatives))
    train += negatives[:cut]
    held += negatives[cut:]
    rng.shuffle(train)
    return train, held


_FEATURE_CACHE = {}


def cached_features(lines):
    key = tuple(lines)
    if key not in _FEATURE_CACHE:
        features = extract_features(lines)
        _FEATURE_CACHE[key] = [features[name] for name in FEATURE_NAMES]
    return _FEATURE_CACHE[key]


def design_matrix(records):
    import numpy as np

    X = np.array(
        [cached_features(r["lines"]) for r in records],
        dtype=float,
    )
    y = np.array([r.get("label", 0) for r in records], dtype=float)
    # Balance classes, and within each class soften the length
    # distribution so "many lines" alone is not the classifier:
    # scrollback negatives are mostly single-line, art is not.
    weights = np.ones(len(records), dtype=float)
    for label in (0, 1):
        idx = [i for i, r in enumerate(records) if r.get("label", 0) == label]
        if not idx:
            continue
        buckets = Counter(length_bucket(len(records[i]["lines"])) for i in idx)
        for i in idx:
            bucket = length_bucket(len(records[i]["lines"]))
            weights[i] = 1.0 / math.sqrt(buckets[bucket])
        mean_w = weights[idx].mean()
        weights[idx] *= (len(records) / (2.0 * len(idx))) / mean_w
    return X, y, weights


def fit_logistic(X, y, sample_weight, l2=1.0):
    import numpy as np
    from scipy.optimize import minimize

    means = np.average(X, axis=0, weights=sample_weight)
    var = np.average((X - means) ** 2, axis=0, weights=sample_weight)
    scales = np.sqrt(var)
    scales[scales == 0] = 1.0
    Z = np.clip((X - means) / scales, -6.0, 6.0)
    wsum = sample_weight.sum()

    def loss_and_grad(params):
        w, b = params[:-1], params[-1]
        z = Z @ w + b
        # log(1+exp(z)) stably
        loglik_terms = np.logaddexp(0.0, z) - y * z
        loss = np.sum(sample_weight * loglik_terms) / wsum
        loss += l2 * np.sum(w * w) / (2.0 * len(y))
        p = 1.0 / (1.0 + np.exp(-np.clip(z, -60, 60)))
        grad_w = Z.T @ (sample_weight * (p - y)) / wsum + l2 * w / len(y)
        grad_b = np.sum(sample_weight * (p - y)) / wsum
        return loss, np.append(grad_w, grad_b)

    result = minimize(
        loss_and_grad,
        np.zeros(X.shape[1] + 1),
        jac=True,
        method="L-BFGS-B",
        options={"maxiter": 500},
    )
    if not result.success:
        raise RuntimeError(f"logistic fit failed: {result.message}")
    return {
        "means": means,
        "scales": scales,
        "weights": result.x[:-1],
        "intercept": float(result.x[-1]),
    }


def predict(model, records):
    import numpy as np

    X, _y, _w = design_matrix(records)
    Z = np.clip((X - model["means"]) / model["scales"], -6.0, 6.0)
    z = Z @ model["weights"] + model["intercept"]
    return 1.0 / (1.0 + np.exp(-np.clip(z, -60, 60)))


def metrics(y_true, scores, threshold):
    pred = [1 if s >= threshold else 0 for s in scores]
    tp = sum(1 for a, b in zip(y_true, pred) if a == 1 and b == 1)
    fp = sum(1 for a, b in zip(y_true, pred) if a == 0 and b == 1)
    tn = sum(1 for a, b in zip(y_true, pred) if a == 0 and b == 0)
    fn = sum(1 for a, b in zip(y_true, pred) if a == 1 and b == 0)
    precision = tp / (tp + fp) if tp + fp else 0.0
    recall = tp / (tp + fn) if tp + fn else 0.0
    specificity = tn / (tn + fp) if tn + fp else 0.0
    f1 = (
        2 * precision * recall / (precision + recall)
        if precision + recall else 0.0
    )
    return {
        "threshold": threshold,
        "tp": tp, "fp": fp, "tn": tn, "fn": fn,
        "precision": precision,
        "recall": recall,
        "specificity": specificity,
        "balanced_accuracy": (recall + specificity) / 2.0,
        "f1": f1,
    }


def choose_threshold(model, records):
    """Pick threshold on a validation slice of train, favoring precision.

    Shadow disagreements are review work; a threshold that flags half
    of chat as art makes the log useless. Require precision >= 0.90 on
    validation if achievable, then maximize F1.
    """
    scores = predict(model, records)
    y = [r["label"] for r in records]
    candidates = [metrics(y, scores, t / 100.0) for t in range(5, 100, 5)]
    precise = [c for c in candidates if c["precision"] >= 0.90]
    pool = precise or candidates
    return max(pool, key=lambda c: (c["f1"], c["precision"]))["threshold"]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--art-db")
    parser.add_argument("--log-dir")
    parser.add_argument("--art-pieces", type=int, default=3000)
    parser.add_argument("--export-dataset")
    parser.add_argument("--export-bursts")
    parser.add_argument("--dataset")
    parser.add_argument("--bursts")
    parser.add_argument("--out", default="bouncer/art_model_weights.json")
    parser.add_argument("--report")
    parser.add_argument("--l2", type=float, default=30.0)
    args = parser.parse_args()
    rng = random.Random(SEED)

    bursts = None
    if args.art_db and args.log_dir:
        positives, pos_info = load_positives(args.art_db, args.art_pieces, rng)
        synthetic = synthetic_repeated_char(rng)
        pos_info["synthetic_repeated_char"] = len(synthetic)
        bursts = reconstruct_bursts(args.log_dir)
        negatives = load_negatives(bursts)
        dataset = positives + synthetic + negatives
        print(json.dumps({
            **pos_info,
            "scrollback_bursts": len(bursts),
            "negatives_rule_negative": len(negatives),
        }, indent=2))
        if args.export_dataset:
            write_jsonl(args.export_dataset, dataset)
        if args.export_bursts:
            write_jsonl(args.export_bursts, bursts)
        if not args.dataset:
            return
    elif args.dataset:
        dataset = read_jsonl(args.dataset)
        bursts = read_jsonl(args.bursts) if args.bursts else []
        pos_info = {
            "art_variants": sum(
                1 for r in dataset
                if r["label"] == 1 and r.get("source") == "art-db"),
            "art_pieces_sampled": len({
                r["source_id"] for r in dataset
                if r["label"] == 1 and r.get("source") == "art-db"
            }),
            "synthetic_repeated_char": sum(
                1 for r in dataset
                if r.get("source") == "synthetic-repeated-char"),
        }
    else:
        parser.error("give --art-db + --log-dir, or --dataset")

    train, held = split_dataset(dataset, rng)
    # Validation slice of train for threshold choice only.
    val_cut = int(0.85 * len(train))
    fit_records, val_records = train[:val_cut], train[val_cut:]
    X, y, w = design_matrix(fit_records)
    provisional = fit_logistic(X, y, w, l2=args.l2)
    threshold = choose_threshold(provisional, val_records)

    X, y, w = design_matrix(train)
    model = fit_logistic(X, y, w, l2=args.l2)
    held_scores = predict(model, held)
    held_metrics = metrics([r["label"] for r in held], held_scores, threshold)

    disagreements = {"model_art_rule_chat": [], "model_chat_rule_art": []}
    agree = 0
    if bursts:
        scores = predict(model, bursts)
        for burst, score in zip(bursts, scores):
            rule_art, reason, _conf = classify_burst(burst["lines"])
            model_art = bool(score >= threshold)
            if model_art == rule_art:
                agree += 1
            elif model_art:
                disagreements["model_art_rule_chat"].append({
                    "score": float(score), "rule_reason": reason,
                    "nick": burst.get("nick"), "ts": burst.get("ts"),
                    "lines": burst["lines"][:15],
                })
            else:
                disagreements["model_chat_rule_art"].append({
                    "score": float(score), "rule_reason": reason,
                    "nick": burst.get("nick"), "ts": burst.get("ts"),
                    "lines": burst["lines"][:15],
                })
        disagreements["model_art_rule_chat"].sort(
            key=lambda d: -d["score"])
        disagreements["model_chat_rule_art"].sort(
            key=lambda d: d["score"])

    report = {
        "seed": SEED,
        "dataset": {
            **pos_info,
            "negatives_rule_negative": sum(
                1 for r in dataset if r["label"] == 0),
            "train": len(train),
            "held_out": len(held),
            "held_out_positives": sum(1 for r in held if r["label"] == 1),
            "held_out_negatives": sum(1 for r in held if r["label"] == 0),
            "label_provenance": (
                "positives: tcpbot art-db pieces windowed/cropped plus "
                "synthetic repeated-char bursts; negatives: scrollback "
                "bursts current rules call normal_text (assumed chat, "
                "label noise expected)"
            ),
        },
        "held_out_metrics": held_metrics,
        "scrollback_bursts": len(bursts),
        "scrollback_agree": agree,
        "disagreement_counts": {
            k: len(v) for k, v in disagreements.items()
        },
        "disagreement_examples": {
            k: v[:5] for k, v in disagreements.items()
        },
    }

    weights_doc = {
        "version": 1,
        "model": "logistic_regression",
        "threshold": threshold,
        "intercept": model["intercept"],
        "feature_names": FEATURE_NAMES,
        "means": [float(v) for v in model["means"]],
        "scales": [float(v) for v in model["scales"]],
        "weights": [float(v) for v in model["weights"]],
        "metadata": {
            "seed": SEED,
            "trained_records": len(train),
            "held_out_metrics": held_metrics,
            "label_provenance": report["dataset"]["label_provenance"],
            "shadow_only": True,
        },
    }
    Path(args.out).write_text(
        json.dumps(weights_doc, indent=2) + "\n", encoding="utf-8")
    if args.report:
        Path(args.report).write_text(
            json.dumps(report, indent=2) + "\n", encoding="utf-8")
    print(json.dumps({
        k: report[k] for k in (
            "dataset", "held_out_metrics", "scrollback_bursts",
            "scrollback_agree", "disagreement_counts",
        )
    }, indent=2))


if __name__ == "__main__":
    main()
