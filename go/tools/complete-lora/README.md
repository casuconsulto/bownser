# f34 slice 3 — lora voice adapter: assessment + pipeline

status dec 16 2026 ~22:00 cst: colab path chosen by oz (21:58
cst) — colab_train.ipynb ready, nothing trained yet, corpus
unmoved. correction: the local-only corpus constraint below was
tacitus's restated shape, not an oz rule (oz never said those
words; spec f34 + STATUS.md s22). lenovo route below remains
documented as the alternative. serving still local lfm2-oz,
eval-gated. oz go was dec 16 17:19 cst (spec go/SPEC.md f34:
retrieval first, reply second, lora third). oz train-now decision
dec 16 20:43 cst. step 0 verified remotely dec 16 evening via
ollama api from the box: ollama 0.40.22, lfm2:latest =
LFM2-1.2B Q8_0 gguf, so --base LiquidAI/LFM2-1.2B matches.
training host gate: local-agent has no exec tool (read + grant-
gated file writes only), lenovo ssh :2222 exists but no tacitus
key is authorized, ec2 (corpus home) is 2cpu/909mb and cannot
train, corpus may not travel to the vm. two ways through, oz's
pick: (a) authorize the cloud-box key
(ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIKGe4C3tLINRY2KYO15XGM9YYEqIXyHLZjiN8PMtBiFQ
tacitus-cloud-box) in lenovo authorized_keys for :2222, tacitus
drives installs/benchmark/train/merge/ollama-create over tailnet
ssh from the box, corpus ec2->lenovo; or (b) oz runs
run-on-lenovo.ps1 one-paste (installs, synthetic benchmark gate,
corpus scp ec2->lenovo, train, merge, gguf, ollama create,
eval.py holdout comparison). eval.py + runner added dec 16.

## verdict up front

feasible on the lenovo inside ~2h, but not the way the slice was
named. there is no ollama-served adapter for lfm2; the serving
route is a merged gguf under an explicit model name (`lfm2-oz`).
and 300 short messages is a style nudge, not a voice transplant:
retrieval+few-shot (slice 1, live) stays load-bearing either way.
train now as a cheap experiment, or wait for ~1k docs for a
stabler shift — oz's call, gates below.

## lenovo reality (probed dec 16 2026, read-only)

- flyusa-32, windows 11 pro, amd ryzen 5 5500u (6c/12t, zen3,
  avx2, no avx-512/bf16), 40gb ram (37.8 usable), radeon vega
  igpu with 2gb shared vram, no discrete gpu, no cuda. cpu
  training is the only sane route; torch-directml on the vega is
  an experiment, not a speedup promise (recorded dec 6).
- disk c: 41.5gb free of 1.46tb. enough: base checkpoint ~2.5gb
  bf16, merged fp32 ~4.8gb, gguf f16 ~2.4gb, q8_0 ~1.3gb,
  adapter tens of mb, torch cpu env ~1gb.
- ollama listening 0.0.0.0:11434, two llama-server processes
  ~1.35gb resident each (consistent with a ~1.2b q8-class model
  loaded; which exact checkpoint/quant `lfm2:latest` is was not
  verified — local-agent is read-only with no exec tool, and ssh
  to the lenovo is break-glass only, so ollama's version and
  `ollama show lfm2:latest` are oz-run step 0 below, not probed).
- inference context from slice 1: model leg 1.2-4.2s raw,
  phi4-mini reasoning timed out >120s. modest compute is real;
  the training config is sized to it (short seq, small rank).

## ollama adapter verdict: no, two independent reasons

1. architecture: ollama's safetensors ADAPTER support only ever
   covered llama / mistral / gemma
   (https://ollama.readthedocs.io/en/import/). lfm2 (hybrid
   conv+attention, `Lfm2ForCausalLM`) was never in that list.
2. removal: ollama >=0.34.1 (sep 2026) rejects every Modelfile
   with an ADAPTER line — "LoRA adapters are no longer
   supported" — gguf or safetensors
   (https://khadim.tech/blog/ollama-lora-adapters). whichever
   version the lenovo runs, ADAPTER cannot serve an lfm2 lora.

the route that works, all local:

```
train adapter (peft) -> merge into base (merge_and_unload)
-> llama.cpp convert_hf_to_gguf (llama.cpp supports lfm2 arch)
-> llama-quantize Q8_0 -> ollama create lfm2-oz -f Modelfile
-> BOWNSER_COMPLETE_MODEL=lfm2-oz:latest (explicit, local only)
```

training itself is supported: transformers >=4.55 knows
`Lfm2ForCausalLM`, peft lora target modules per liquid's own
tutorial are attention q/k/v/out_proj, mlp w1/w2/w3, conv
in/out_proj (https://huggingface.co/LiquidAI/LFM2.5-1.2B-Instruct-smoltalk-LoRA).
merged weights are corpus-derived: they live on the lenovo only,
never uploaded, handled like the corpus.

## corpus-size verdict: 300 docs is tiny, honestly

- live corpus dec 16: oz 300 docs (ec2 archive dec 2-16 +
  sent-ledger, filtered/deduped). no deeper history exists to
  mine: cloudzy /srv/projects/bownser/logs/irc-*.ndjson starts
  2026-12-02 (15 files, checked dec 16, names/counts only).
  corpus expansion from scrollback is not available; growth is
  forward-only at ~21 kept docs/day observed.
- 300 short messages ≈ 4-6k tokens of actual voice. prefix
  splits (prep.py, <=3/doc) make ~810 prompt examples, but they
  are correlated views of the same 270 train docs, not new
  information. expect: casing/punctuation/shortness/slang-
  spelling prior shift, some memorized phrases surfacing.
  do not expect: topic memory (that is retrieval's job, already
  live), reliable long completions, or immunity to overfit
  narrowing (rank 8, 2 epochs, dropout 0.05 is the guardrail;
  more epochs on 300 docs memorizes, it does not generalize).
- vs few-shot retrieval already live: retrieval injects 4
  similar real messages per request — specific memory plus much
  of the voice, always current, zero training. lora's marginal
  gains are (a) consistent style when retrieval finds nothing
  similar, (b) a shorter prompt if few-shot examples drop
  (prep --examples 0 default), which is also a latency lever
  against slice 1's missed ~300ms budget, (c) reply mode
  (slice 2) voice when there is no prefix to retrieve against.
  none of these retire retrieval.
- minimum viable: ~1k docs for a stabler style shift (~5 more
  weeks at observed rate), ~2k+ before retrain cadence talk
  (spec's monthly) means much. 300 is enough to prove the
  pipeline end-to-end and measure direction on holdout.

## time estimate (formula in train_lora.py, benchmark-gated)

config: rank 8, alpha 16, batch 8, epochs 2, plain docs x3/epoch,
max_len 192, cpu fp32, 810 prompt + 810 plain rows/epoch from a
300-doc corpus (synthetic dry-run counts, dec 16):

- LFM2-1.2B: ~406 steps, est 65-119 min. inside ~2h, top end
  close enough that the benchmark gate decides.
- LFM2-700M: est 38-69 min. LFM2-350M: est 19-35 min, and the
  fastest ghost at serving time; quality drop is oz-eyeball
  territory, autocomplete may not need 1.2b.
- estimate assumes 120-220 gflops effective torch-cpu on the
  5500u. `--benchmark` (synthetic batches, no corpus) measures
  real sec/step on the lenovo before any corpus travels. if
  benchmark says >2h for 1.2b: drop to 700m or epochs 1, in
  that order.

## pipeline (this dir)

- `prep.py` — corpus export (one json string/line, the daemon's
  complete-corpus shape) -> train.jsonl (prompt-shaped,
  byte-mirror of internal/complete.BuildPrompt, completion-only
  loss) + plain.jsonl (voice prior) + holdout.jsonl (1-in-10,
  deterministic, never trained). stdlib only, counts-only
  output, out dir 0700 / files 0600 where the os allows.
  `--synthetic N` for dry-runs. `--examples K` bakes retrieved-
  style example lines into training prompts (default 0).
- `train_lora.py` — peft lora cpu training, `--dry-run` (no
  torch, validates + estimates), `--benchmark` (synthetic step
  timing), `--merge-out` (merge adapter into base). loss values
  and counts in logs, never example text.
- `Modelfile.example` — FROM merged gguf only, no ADAPTER line.
- `requirements.txt` — named installs, oz-run (below).
- `test_prep.py` — synthetic-only unittests, 6 green dec 16.
  dry-run proof: synthetic 300 -> 810 examples, estimates above.

serving-side note: if training uses --examples 0, the daemon
prompt should drop its example lines for lfm2-oz (shorter =
faster, and train/serve shapes match). that is a small daemon
change (prompt variant keyed on model name or env), not built
here; slice 1 prompt stays until oz picks the variant. training
with --examples 4 matches today's prompt exactly at today's
latency. either is coherent; mixing them is not.

## oz-run steps (exact; nothing here runs itself)

0. verify the base: `ollama --version` and
   `ollama show lfm2:latest` on the lenovo. if lfm2:latest is
   not LFM2-1.2B-class, pick the matching --base (350m/700m/
   1.2b) or accept a base change as part of the experiment.
1. installs on the lenovo (named, not done by tacitus):
   python 3.11+ venv, `pip install -r requirements.txt`
   (torch cpu wheel, transformers>=4.55, peft, accelerate,
   safetensors); llama.cpp checkout or release binaries for
   convert_hf_to_gguf.py + llama-quantize; base weights download
   from huggingface LiquidAI/LFM2-1.2B (~2.5gb, public weights,
   no corpus involved). set the training dir acl to oz-only —
   windows ignores the 0600/0700 prep.py requests.
2. benchmark gate, synthetic only, no corpus on the lenovo yet:
   `prep.py --synthetic 300 --out data-synth`, then
   `train_lora.py --data data-synth --benchmark`. proceed only
   if est_minutes fits the budget oz accepts.
3. corpus travel, the one move: ec2
   <LOG_DIR>/complete-corpus/oz.ndjson -> lenovo training dir,
   tailnet only (scp over tailscale ssh / tailnet share), 0600
   equivalent acl, never via cloud storage, chat, or git. it
   does not leave ec2/box/lenovo. delete the lenovo copy after
   prep if oz wants the smallest footprint; train.jsonl is
   equally private either way.
4. `prep.py --corpus oz.ndjson --out data` (counts only out),
   `train_lora.py --data data --dry-run`, then
   `train_lora.py --data data --out out/adapter`.
5. `train_lora.py --adapter out/adapter --merge-out out/merged`,
   llama.cpp `convert_hf_to_gguf.py out/merged --outfile
   lfm2-oz-f16.gguf --outtype f16`, `llama-quantize
   lfm2-oz-f16.gguf lfm2-oz-q8_0.gguf Q8_0`,
   `ollama create lfm2-oz -f Modelfile` (Modelfile.example
   renamed, gguf beside it).
6. eval before serving: holdout continuation comparison base vs
   lfm2-oz (counts/scores only in any report), then oz eyeball
   in hardchats preview with BOWNSER_COMPLETE_MODEL flipped to
   lfm2-oz:latest on the daemon (explicit model, rollback =
   flip back to lfm2:latest). no channel sends as proof.

## options ranked (if oz defers or benchmark fails)

1. train now on 1.2b as pipeline proof, retrieval stays primary,
   retrain at ~1k docs. cost: one lenovo evening, mostly idle.
2. smaller base (700m/350m): faster train, faster ghost (helps
   the slice-1 latency miss), some quality risk. 350m+lora+
   retrieval is a plausible permanent shape, not just a fallback.
3. wait for corpus growth (~1k docs, ~5 weeks) and train once,
   better. retrieval-only meanwhile loses nothing already live.
4. retrieval-only forever: zero training cost, voice ceiling is
   few-shot; reply mode gets no voice prior. legitimate end
   state if ghost feel is already acceptable.
5. cloud training: CHOSEN by oz dec 16 2026 21:58 cst (colab).
   the "local-only rule" it supposedly violated was tacitus
   framing, not oz's (see status header). corpus travels to
   google for training; serving stays local.

## blockers / unknowns

- ollama version + exact lfm2:latest checkpoint unverified
  (no exec route; oz-run step 0). does not change the adapter
  verdict either way.
- train time is an estimate until --benchmark runs on the
  lenovo. 1.2b top end (119m) is near the ~2h line.
- windows acl for corpus/training dir is manual (step 1).
- daemon prompt variant for --examples 0 not built (named above).

## colab path (oz, dec 16 2026 21:58 cst)

`colab_train.ipynb` in this dir. oz steps, exact:

1. get the corpus onto the lenovo (corpus contents never in
   chat/logs/commits). corpus lives on ec2
   (ubuntu@54.204.96.124:/srv/projects/bownser/logs/complete-corpus/oz.ndjson,
   0600 ubuntu) — NOT on cloud.casuconsulto.click (cloudzy), the
   earlier step naming that host was wrong (oz hit no-such-file
   dec 16 22:01 cst). staged copy on cloudzy under oz's home,
   sha256-verified against ec2 (a4acd6f8... dec 16):
   `scp oz@cloud.casuconsulto.click:/home/oz/complete-corpus/oz.ndjson .`
2. open the notebook in colab (drive copy or upload the .ipynb
   from this repo), runtime > change runtime type > gpu.
3. runtime > run all; when the file picker appears in cell 3,
   upload `oz.ndjson`.
4. wait for training (minutes on t4), cell 8 downloads
   `lfm2-oz-q8_0.gguf` + `holdout.jsonl`.
5. runtime > disconnect and delete runtime (corpus copy dies
   with the colab vm). delete the lenovo oz.ndjson too if wanted.
6. lenovo serving: gguf beside a Modelfile (`FROM
   ./lfm2-oz-q8_0.gguf`, see Modelfile.example),
   `ollama create lfm2-oz -f Modelfile`.
7. eval before serving: `python3 eval.py --holdout
   holdout.jsonl --host http://127.0.0.1:11434` (base
   lfm2:latest vs candidate lfm2-oz:latest). flip
   `BOWNSER_COMPLETE_MODEL=lfm2-oz:latest` on the daemon only
   if candidate beats base; rollback = flip back.

train_lora.py --device/--dtype (default cpu/fp32) is what makes
the same script run both places; notebook passes cuda/bf16,
merge fp32.
