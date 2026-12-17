#!/usr/bin/env python3
"""f34 slice 3 eval: base lfm2 vs lfm2-oz on holdout continuations.

runs wherever ollama is reachable (lenovo local, or box over
tailnet). prompts are prep.py holdout docs split at a word
boundary, shaped like internal/complete.BuildPrompt with no
examples (matches --examples 0 training). scores: exact next
word, word overlap of generated vs true continuation, latency.
prints aggregates only unless --show (side-by-sides are oz's own
words; --show is for oz's eyes on his own machine/report).
"""
import argparse
import json
import time
import urllib.request

PROMPT_HEAD = "autocomplete this person's chat message in their voice. examples they sent:\n"
PROMPT_MID = "\noutput only the next words of the partial message, no quotes or explanation.\npartial: "
PROMPT_TAIL = "\ncontinuation:"


def build_prompt(prefix):
    return PROMPT_HEAD + PROMPT_MID + prefix + PROMPT_TAIL


def split_doc(doc):
    words = doc.split()
    if len(words) < 4:
        return None
    cut = max(2, len(words) // 2)
    return " ".join(words[:cut]), " ".join(words[cut:])


def score(gen, truth):
    g, t = gen.strip().split(), truth.strip().split()
    if not g or not t:
        return 0.0, 0.0
    exact = 1.0 if g[0].lower() == t[0].lower() else 0.0
    overlap = len(set(w.lower() for w in g) & set(w.lower() for w in t)) / len(set(t))
    return exact, overlap


def generate(host, model, prompt, timeout=60):
    body = json.dumps({
        "model": model, "prompt": prompt, "stream": False,
        "options": {"temperature": 0.2, "num_predict": 16,
                    "stop": ["\n"]},
    }).encode()
    req = urllib.request.Request(
        host.rstrip("/") + "/api/generate", data=body,
        headers={"content-type": "application/json"})
    t0 = time.time()
    with urllib.request.urlopen(req, timeout=timeout) as r:
        out = json.loads(r.read())
    return out.get("response", ""), time.time() - t0


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--holdout", required=True)
    ap.add_argument("--host", default="http://127.0.0.1:11434")
    ap.add_argument("--base", default="lfm2:latest")
    ap.add_argument("--candidate", default="lfm2-oz:latest")
    ap.add_argument("--limit", type=int, default=30)
    ap.add_argument("--show", type=int, default=0,
                    help="print N side-by-sides (oz's own words)")
    args = ap.parse_args()

    docs = []
    with open(args.holdout, encoding="utf-8") as f:
        for line in f:
            if line.strip():
                docs.append(json.loads(line)["text"])
    cases = [c for c in (split_doc(d) for d in docs) if c][:args.limit]
    print(f"eval: cases={len(cases)} base={args.base} candidate={args.candidate}")

    results = {}
    shown = 0
    for model in (args.base, args.candidate):
        exacts, overlaps, lats, gens = [], [], [], []
        for prefix, truth in cases:
            gen, lat = generate(args.host, model, build_prompt(prefix))
            e, o = score(gen, truth)
            exacts.append(e); overlaps.append(o); lats.append(lat)
            gens.append(gen.strip())
        n = max(1, len(cases))
        results[model] = (sum(exacts) / n, sum(overlaps) / n,
                          sorted(lats)[len(lats) // 2] if lats else 0)
        print(f"eval: {model} exact_next_word={results[model][0]:.3f} "
              f"word_overlap={results[model][1]:.3f} "
              f"latency_p50={results[model][2]:.2f}s")
        if args.show and model == args.candidate:
            for (prefix, truth), gen in list(zip(cases, gens))[:args.show]:
                print(f"  partial: {prefix!r}\n  true:    {truth!r}\n  lfm2-oz: {gen!r}")
                shown += 1
    b, c = results[args.base], results[args.candidate]
    verdict = "candidate" if (c[0] + c[1]) > (b[0] + b[1]) else "base"
    print(f"eval: verdict={verdict} (exact+overlap; latency p50 "
          f"base={b[2]:.2f}s candidate={c[2]:.2f}s)")
    return 0


if __name__ == "__main__":
    raise SystemExit(main())
