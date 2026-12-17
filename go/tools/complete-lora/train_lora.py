#!/usr/bin/env python3
"""f34 slice 3: lora train (cpu) + merge for merged-gguf serving.

serving reality (dec 16 2026 assessment, README.md): ollama cannot
serve a lora adapter for the lfm2 architecture -- safetensors
ADAPTER support was llama/mistral/gemma only, and ollama >=0.34.1
removed ADAPTER entirely. the route is: train adapter -> merge
into base (peft merge_and_unload) -> llama.cpp convert_hf_to_gguf
-> llama-quantize -> ollama create lfm2-oz FROM ./merged.gguf.
the merged weights are corpus-derived, treated like the corpus
itself. training host: lenovo cpu originally; colab gpu chosen
by oz dec 16 2026 21:58 cst (colab_train.ipynb) -- the
local-only constraint was tacitus framing, not an oz rule.

training shape: prompt-shaped examples from prep.py (chat template
user turn = slice-1 BuildPrompt, completion = continuation,
loss on completion only) mixed with plain docs (raw text, full
loss, voice prior). cpu fp32 by default: the lenovo ryzen 5 5500u
has no bf16 avx-512 and no cuda; torch-directml on the vega igpu
is an experiment, not a promise.

--dry-run needs no torch: validates data counts + config and
prints the step/time estimate formula inputs. run --benchmark on
the lenovo (synthetic batches, no corpus) before any real corpus
travels: it times real fwd/bwd steps and extrapolates the run.
"""

import argparse
import json
import os
import sys
import time

BASES = {
    # name: approx params (billions), for the time estimate only
    "LiquidAI/LFM2-350M": 0.35,
    "LiquidAI/LFM2-700M": 0.70,
    "LiquidAI/LFM2-1.2B": 1.2,
    "LiquidAI/LFM2-2.6B": 2.6,
}


def load_jsonl(path):
    rows = []
    with open(path, encoding="utf-8") as f:
        for line in f:
            line = line.strip()
            if line:
                rows.append(json.loads(line))
    return rows


def estimate(args, n_prompt, n_plain):
    per_epoch = n_prompt + n_plain * args.plain_repeat
    steps = -(-per_epoch // args.batch) * args.epochs
    # training flops ~6*N*T; T = tokens per step. prompt examples
    # carry ~55 tokens of instruction+prefix+completion, plain docs
    # ~18. lenovo effective torch-cpu throughput assumed 120-220
    # gflops (zen3 6c avx2, 25-40% of peak) -- benchmark replaces
    # this guess with a measurement.
    toks = (n_prompt * 55 + n_plain * args.plain_repeat * 18) \
        / max(per_epoch, 1) * args.batch
    n = BASES.get(args.base, 1.2) * 1e9
    flops = 6 * n * toks * steps
    lo, hi = flops / 220e9 / 60, flops / 120e9 / 60
    return steps, toks, lo, hi


def dry_run(args):
    train = load_jsonl(os.path.join(args.data, "train.jsonl"))
    plain = load_jsonl(os.path.join(args.data, "plain.jsonl"))
    holdout_path = os.path.join(args.data, "holdout.jsonl")
    holdout = load_jsonl(holdout_path) if os.path.exists(holdout_path) else []
    assert all("prompt" in r and "completion" in r for r in train), \
        "train.jsonl rows need prompt+completion"
    assert all("text" in r for r in plain), "plain.jsonl rows need text"
    steps, toks, lo, hi = estimate(args, len(train), len(plain))
    print(f"dry-run: base={args.base} rank={args.rank} alpha={args.alpha} "
          f"lr={args.lr} batch={args.batch} epochs={args.epochs} "
          f"plain_repeat={args.plain_repeat} max_len={args.max_len}")
    print(f"dry-run: prompt_examples={len(train)} plain_docs={len(plain)} "
          f"holdout={len(holdout)} (counts only)")
    print(f"dry-run: steps~{steps} tokens/step~{toks:.0f} "
          f"est_minutes~{lo:.0f}-{hi:.0f} on lenovo-class cpu "
          f"(estimate; --benchmark measures)")
    print("dry-run: ok, no torch imported, nothing trained")
    return 0


def resolve_device_dtype(args):
    import torch
    device = args.device
    if device == "auto":
        device = "cuda" if torch.cuda.is_available() else "cpu"
    dtype = {"fp32": torch.float32, "bf16": torch.bfloat16,
             "fp16": torch.float16}[args.dtype]
    return device, dtype


def build_model(args):
    import torch
    from peft import LoraConfig, get_peft_model
    from transformers import AutoModelForCausalLM, AutoTokenizer

    torch.set_num_threads(args.threads or os.cpu_count() or 4)
    device, dtype = resolve_device_dtype(args)
    args._device = device
    tok = AutoTokenizer.from_pretrained(args.base)
    model = AutoModelForCausalLM.from_pretrained(
        args.base, dtype=dtype).to(device)
    targets = ["q_proj", "k_proj", "v_proj", "out_proj",
               "w1", "w2", "w3"]
    if args.conv_targets:
        # in_proj/out_proj also hits conv blocks (suffix match);
        # out_proj already listed covers attn+conv both.
        targets.append("in_proj")
    cfg = LoraConfig(r=args.rank, lora_alpha=args.alpha,
                     lora_dropout=args.dropout, bias="none",
                     task_type="CAUSAL_LM", target_modules=targets)
    model = get_peft_model(model, cfg)
    model.print_trainable_parameters()  # counts only
    return tok, model


def encode(tok, args):
    """tokenized rows: input_ids + labels (-100 = masked)."""
    rows = []
    eos = tok.eos_token_id
    for r in load_jsonl(os.path.join(args.data, "train.jsonl")):
        prompt = tok.apply_chat_template(
            [{"role": "user", "content": r["prompt"]}],
            tokenize=False, add_generation_prompt=True)
        p_ids = tok(prompt, add_special_tokens=False)["input_ids"]
        c_ids = tok(r["completion"], add_special_tokens=False)["input_ids"]
        ids = (p_ids + c_ids + [eos])[:args.max_len]
        labels = ([-100] * len(p_ids) + c_ids + [eos])[:args.max_len]
        rows.append((ids, labels))
    plain = load_jsonl(os.path.join(args.data, "plain.jsonl"))
    for _ in range(args.plain_repeat):
        for r in plain:
            ids = (tok(r["text"], add_special_tokens=False)["input_ids"]
                   + [eos])[:args.max_len]
            rows.append((ids, list(ids)))
    return rows


def collate(batch, pad_id, device="cpu"):
    import torch
    width = max(len(ids) for ids, _ in batch)
    input_ids, labels, attn = [], [], []
    for ids, lab in batch:
        pad = width - len(ids)
        input_ids.append(ids + [pad_id] * pad)
        labels.append(lab + [-100] * pad)
        attn.append([1] * len(ids) + [0] * pad)
    return (torch.tensor(input_ids, device=device),
            torch.tensor(labels, device=device),
            torch.tensor(attn, device=device))


def train(args):
    import random

    import torch
    tok, model = build_model(args)
    rows = encode(tok, args)
    pad_id = tok.pad_token_id if tok.pad_token_id is not None \
        else tok.eos_token_id
    steps_per_epoch = -(-len(rows) // args.batch)
    total = steps_per_epoch * args.epochs
    print(f"train: rows={len(rows)} steps={total} base={args.base} "
          f"(counts only)")
    opt = torch.optim.AdamW(
        (p for p in model.parameters() if p.requires_grad),
        lr=args.lr, weight_decay=0.0)
    warmup = max(1, total // 20)

    def lr_at(step):
        if step < warmup:
            return args.lr * (step + 1) / warmup
        import math
        t = (step - warmup) / max(1, total - warmup)
        return args.lr * 0.5 * (1 + math.cos(math.pi * t))

    rng = random.Random(args.seed)
    step = 0
    t0 = time.time()
    model.train()
    for epoch in range(args.epochs):
        rng.shuffle(rows)
        for i in range(0, len(rows), args.batch):
            for g in opt.param_groups:
                g["lr"] = lr_at(step)
            input_ids, labels, attn = collate(
                rows[i:i + args.batch], pad_id, args._device)
            out = model(input_ids=input_ids, attention_mask=attn,
                        labels=labels)
            out.loss.backward()
            torch.nn.utils.clip_grad_norm_(
                (p for p in model.parameters() if p.requires_grad), 1.0)
            opt.step()
            opt.zero_grad(set_to_none=True)
            step += 1
            if step % 10 == 0 or step == total:
                # loss value only; never example text
                print(f"train: step {step}/{total} epoch {epoch + 1} "
                      f"loss {out.loss.item():.4f} "
                      f"elapsed {time.time() - t0:.0f}s")
    os.makedirs(args.out, exist_ok=True)
    model.save_pretrained(args.out)
    tok.save_pretrained(args.out)
    print(f"train: adapter saved to {args.out} "
          f"in {time.time() - t0:.0f}s")
    return 0


def benchmark(args):
    """time synthetic fwd/bwd steps; no corpus involved."""
    import torch
    tok, model = build_model(args)
    vocab = tok.vocab_size
    seq = args.benchmark_seq
    batch = [(torch.randint(0, vocab, (seq,)).tolist(),) * 1
             for _ in range(args.batch)]
    rows = [(ids[0], list(ids[0])) for ids in batch]
    pad_id = tok.eos_token_id
    opt = torch.optim.AdamW(
        (p for p in model.parameters() if p.requires_grad), lr=args.lr)
    model.train()
    times = []
    for i in range(args.benchmark_steps + 1):  # first = warmup
        input_ids, labels, attn = collate(rows, pad_id, args._device)
        t0 = time.time()
        out = model(input_ids=input_ids, attention_mask=attn,
                    labels=labels)
        out.loss.backward()
        opt.step()
        opt.zero_grad(set_to_none=True)
        if i > 0:
            times.append(time.time() - t0)
    per = sum(times) / len(times)
    train_rows = load_jsonl(os.path.join(args.data, "train.jsonl")) \
        if args.data else []
    plain_rows = load_jsonl(os.path.join(args.data, "plain.jsonl")) \
        if args.data else []
    steps, toks, _, _ = estimate(args, len(train_rows), len(plain_rows))
    # scale measured step (batch x benchmark_seq tokens) to the
    # estimated mean tokens/step of the real run
    scaled = per * toks / (args.batch * seq)
    print(f"benchmark: base={args.base} batch={args.batch} seq={seq} "
          f"sec/step={per:.1f} scaled_sec/step~{scaled:.1f} "
          f"steps~{steps} est_minutes~{scaled * steps / 60:.0f}")
    return 0


def merge(args):
    import torch
    from peft import PeftModel
    from transformers import AutoModelForCausalLM, AutoTokenizer
    _, dtype = resolve_device_dtype(args)
    base = AutoModelForCausalLM.from_pretrained(
        args.base, dtype=dtype)
    model = PeftModel.from_pretrained(base, args.adapter)
    merged = model.merge_and_unload()
    os.makedirs(args.merge_out, exist_ok=True)
    merged.save_pretrained(args.merge_out)
    AutoTokenizer.from_pretrained(args.base).save_pretrained(
        args.merge_out)
    print(f"merge: merged checkpoint in {args.merge_out} "
          f"(corpus-derived weights)")
    return 0


def main(argv=None):
    ap = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    ap.add_argument("--data", help="prep.py output dir")
    ap.add_argument("--base", default="LiquidAI/LFM2-1.2B",
                    help="hf base checkpoint (350M/700M/1.2B/2.6B)")
    ap.add_argument("--out", default="out/adapter")
    ap.add_argument("--rank", type=int, default=8)
    ap.add_argument("--alpha", type=int, default=16)
    ap.add_argument("--dropout", type=float, default=0.05)
    ap.add_argument("--lr", type=float, default=1e-4)
    ap.add_argument("--batch", type=int, default=8)
    ap.add_argument("--epochs", type=int, default=2)
    ap.add_argument("--plain-repeat", type=int, default=3,
                    help="plain docs repeated per epoch (voice prior)")
    ap.add_argument("--max-len", type=int, default=192)
    ap.add_argument("--threads", type=int, default=0)
    ap.add_argument("--device", default="cpu",
                    choices=["cpu", "cuda", "auto"],
                    help="cpu default (lenovo); cuda for colab")
    ap.add_argument("--dtype", default="fp32",
                    choices=["fp32", "bf16", "fp16"],
                    help="fp32 default (lenovo cpu); bf16 on colab gpu")
    ap.add_argument("--seed", type=int, default=343)
    ap.add_argument("--conv-targets", action="store_true",
                    help="also adapt conv in_proj (liquid tutorial set)")
    ap.add_argument("--dry-run", action="store_true")
    ap.add_argument("--benchmark", action="store_true")
    ap.add_argument("--benchmark-steps", type=int, default=5)
    ap.add_argument("--benchmark-seq", type=int, default=96)
    ap.add_argument("--merge-out", help="merge --adapter into base here")
    ap.add_argument("--adapter", help="adapter dir for --merge-out")
    args = ap.parse_args(argv)

    if args.merge_out:
        if not args.adapter:
            ap.error("--merge-out needs --adapter")
        return merge(args)
    if not args.data and not args.benchmark:
        ap.error("--data required (prep.py output dir)")
    if args.dry_run:
        return dry_run(args)
    if args.benchmark:
        return benchmark(args)
    return train(args)


if __name__ == "__main__":
    sys.exit(main())
