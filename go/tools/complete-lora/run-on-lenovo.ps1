# f34 slice 3 one-paste runner for the lenovo (oz-run).
# pure ascii (powershell 5.1). run from the complete-lora dir:
#   powershell -ExecutionPolicy Bypass -File .\run-on-lenovo.ps1
# phases: installs -> synthetic benchmark gate -> corpus scp from
# ec2 -> prep -> train -> merge -> gguf -> quantize -> ollama
# create lfm2-oz -> eval. corpus/weights stay on this machine.
# stops at the benchmark gate for a yes/no before corpus moves.
param(
  [string]$Work = "$env:USERPROFILE\complete-lora-work",
  [string]$Ec2Corpus = "ubuntu@54.204.96.124:/srv/projects/bownser/logs/complete-corpus/oz.ndjson",
  [switch]$SkipBenchmarkGate
)
$ErrorActionPreference = "Stop"
$Here = Split-Path -Parent $MyInvocation.MyCommand.Path
New-Item -ItemType Directory -Force $Work | Out-Null
Set-Location $Work
Write-Host "work dir: $Work"

ollama --version
ollama show lfm2:latest | Select-Object -First 5

if (-not (Test-Path "$Work\venv\Scripts\python.exe")) {
  py -3 -m venv "$Work\venv"
}
$Py = "$Work\venv\Scripts\python.exe"
& $Py -m pip install --upgrade pip
& $Py -m pip install -r "$Here\requirements.txt"
& $Py -m pip install gguf sentencepiece protobuf

if (-not (Test-Path "$Work\llama.cpp\convert_hf_to_gguf.py")) {
  git clone --depth 1 https://github.com/ggml-org/llama.cpp "$Work\llama.cpp"
}

# synthetic benchmark gate: no corpus on this machine yet
& $Py "$Here\prep.py" --synthetic 300 --out "$Work\data-synth"
& $Py "$Here\train_lora.py" --data "$Work\data-synth" --benchmark
if (-not $SkipBenchmarkGate) {
  $ok = Read-Host "benchmark above: est_minutes within budget? type yes to fetch corpus and train"
  if ($ok -ne "yes") { Write-Host "stopped at benchmark gate; nothing fetched"; exit 0 }
}

# corpus: ec2 -> lenovo direct, never cloud/chat/git
if (-not (Test-Path "$Work\oz.ndjson")) {
  scp $Ec2Corpus "$Work\oz.ndjson"
}
& $Py "$Here\prep.py" --corpus "$Work\oz.ndjson" --out "$Work\data"
& $Py "$Here\train_lora.py" --data "$Work\data" --dry-run

# train (long; progress every 10 steps, loss+counts only)
& $Py "$Here\train_lora.py" --data "$Work\data" --out "$Work\out\adapter" 2>&1 |
  Tee-Object "$Work\train.log"

& $Py "$Here\train_lora.py" --adapter "$Work\out\adapter" --merge-out "$Work\out\merged"
& $Py "$Work\llama.cpp\convert_hf_to_gguf.py" "$Work\out\merged" `
  --outfile "$Work\lfm2-oz-f16.gguf" --outtype f16

$Quant = Get-ChildItem "$Work" -Recurse -Filter "llama-quantize.exe" |
  Select-Object -First 1
if (-not $Quant) {
  Write-Host "llama-quantize.exe not found: download a llama.cpp windows cpu release zip,"
  Write-Host "unzip into $Work, then re-run. f16 gguf is ready at $Work\lfm2-oz-f16.gguf"
  exit 1
}
& $Quant.FullName "$Work\lfm2-oz-f16.gguf" "$Work\lfm2-oz-q8_0.gguf" Q8_0
Copy-Item "$Here\Modelfile.example" "$Work\Modelfile" -Force
ollama create lfm2-oz -f "$Work\Modelfile"
ollama show lfm2-oz:latest | Select-Object -First 5

& $Py "$Here\eval.py" --holdout "$Work\data\holdout.jsonl" --show 5
Write-Host "done. serving flip is separate: BOWNSER_COMPLETE_MODEL=lfm2-oz:latest"
Write-Host "rollback: flip back to lfm2:latest. corpus copy: $Work\oz.ndjson (delete if wanted)"
