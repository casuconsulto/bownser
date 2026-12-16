#!/usr/bin/env python3
"""f34 slice 3: corpus export -> lora training data. stdlib only.

input: the daemon's complete-corpus export shape, one json string
per line (<LOG_DIR>/complete-corpus/<user>.ndjson, 0600). contents
are private: this script prints counts only, never message text.

output (in --out dir, created 0700, files 0600 where the os allows):
  train.jsonl    {"prompt": ..., "completion": ...} prompt-shaped
                 examples matching internal/complete.BuildPrompt
                 byte shape (instruction, optional example lines,
                 partial/continuation), completion-only loss target
  plain.jsonl    {"text": ...} one doc per line, plain-lm voice
                 prior training
  holdout.jsonl  {"text": ...} held-out docs for eval, never trained

each doc yields up to --splits prefix->continuation examples at
word boundaries (prefix >= 2 words, continuation >= 1 word).
splits multiply a tiny corpus but are highly correlated; they do
not create new information. holdout is deterministic (every
--holdout-every-th doc after a seeded shuffle).

--synthetic N generates N fake docs in-memory instead of reading a
corpus, for pipeline dry-runs. synthetic text is obviously fake
and safe to print counts about.
"""

import argparse
import hashlib
import json
import os
import random
import sys

# byte-shape mirror of go/internal/complete/model.go BuildPrompt.
# if that prompt changes, change this too (train/serve mismatch
# silently wastes the adapter).
PROMPT_HEAD = "autocomplete this person's chat message in their voice. examples they sent:\n"
PROMPT_MID = "\noutput only the next words of the partial message, no quotes or explanation.\npartial: "
PROMPT_TAIL = "\ncontinuation:"


def build_prompt(prefix, examples):
    b = [PROMPT_HEAD]
    for ex in examples:
        b.append("- " + ex + "\n")
    b.append(PROMPT_MID + prefix + PROMPT_TAIL)
    return "".join(b)


def load_corpus(path):
    docs = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if not line:
                continue
            v = json.loads(line)
            if isinstance(v, str):
                docs.append(v)
            elif isinstance(v, dict) and isinstance(v.get("text"), str):
                docs.append(v["text"])  # tolerate ledger-shaped rows
    return docs


def synthetic_docs(n, seed):
    rng = random.Random(seed)
    starts = ["synthetic", "fake", "placeholder", "dry run", "test"]
    mids = ["message", "example", "sample", "line", "doc"]
    ends = ["number", "entry", "item", "row", "unit"]
    return [
        f"{rng.choice(starts)} {rng.choice(mids)} {rng.choice(ends)} {i} for pipeline checks only"
        for i in range(n)
    ]


def splits_for(doc, max_splits, rng):
    words = doc.split()
    if len(words) < 3:
        return []
    cuts = list(range(2, len(words)))  # prefix words count
    rng.shuffle(cuts)
    out = []
    for c in sorted(cuts[:max_splits]):
        out.append((" ".join(words[:c]), " " + " ".join(words[c:])))
    return out


def write_jsonl(path, rows):
    fd = os.open(path, os.O_WRONLY | os.O_CREAT | os.O_TRUNC, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as f:
        for r in rows:
            f.write(json.dumps(r, ensure_ascii=False) + "\n")


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--corpus", help="complete-corpus <user>.ndjson export")
    ap.add_argument("--synthetic", type=int, default=0,
                    help="generate N synthetic docs instead of reading --corpus")
    ap.add_argument("--out", required=True, help="output dir (created 0700)")
    ap.add_argument("--splits", type=int, default=3,
                    help="max prefix splits per doc (default 3)")
    ap.add_argument("--examples", type=int, default=0,
                    help="retrieved-example lines per prompt (default 0: "
                         "adapter replaces few-shot, shorter prompt = "
                         "faster ghost; >0 matches slice-1 prompt)")
    ap.add_argument("--holdout-every", type=int, default=10,
                    help="hold out 1 in N docs for eval (default 10)")
    ap.add_argument("--seed", type=int, default=343)
    args = ap.parse_args(argv)

    if bool(args.corpus) == bool(args.synthetic):
        ap.error("exactly one of --corpus / --synthetic N")
    docs = synthetic_docs(args.synthetic, args.seed) if args.synthetic \
        else load_corpus(args.corpus)
    if not docs:
        print("prep: 0 docs, nothing to do", file=sys.stderr)
        return 1

    rng = random.Random(args.seed)
    order = list(range(len(docs)))
    rng.shuffle(order)
    holdout_idx = set(order[::args.holdout_every]) if args.holdout_every > 1 else set()
    train_docs = [d for i, d in enumerate(docs) if i not in holdout_idx]
    holdout_docs = [d for i, d in enumerate(docs) if i in holdout_idx]

    examples = []
    for doc in train_docs:
        for prefix, completion in splits_for(doc, args.splits, rng):
            ex = []
            if args.examples > 0:
                pool = [d for d in train_docs if d != doc]
                ex = rng.sample(pool, min(args.examples, len(pool)))
            examples.append({
                "prompt": build_prompt(prefix, ex),
                "completion": completion,
            })
    rng.shuffle(examples)

    os.makedirs(args.out, mode=0o700, exist_ok=True)
    try:
        os.chmod(args.out, 0o700)
    except OSError:
        pass  # windows: acl is oz's step, named in README
    write_jsonl(os.path.join(args.out, "train.jsonl"), examples)
    write_jsonl(os.path.join(args.out, "plain.jsonl"),
                [{"text": d} for d in train_docs])
    write_jsonl(os.path.join(args.out, "holdout.jsonl"),
                [{"text": d} for d in holdout_docs])

    # counts + a hash of counts only. never contents.
    digest = hashlib.sha256(
        f"{len(docs)}/{len(train_docs)}/{len(holdout_docs)}/{len(examples)}"
        .encode()).hexdigest()[:12]
    print(f"prep: docs={len(docs)} train_docs={len(train_docs)} "
          f"holdout={len(holdout_docs)} prompt_examples={len(examples)} "
          f"splits<={args.splits} examples_in_prompt={args.examples} "
          f"counts_digest={digest}")
    return 0


if __name__ == "__main__":
    sys.exit(main())
