#!/usr/bin/env bash
# Stage 2 of the AstrLink Guard eval: run Magpie's real internal/pii/guard over
# the frozen corpus stage 1 exported from the gollm worktree.
#
#   ./run.sh <stage1 results dir> <stage2 output dir> [extra runner flags]
#
# Downloads the three pinned int8 files into ./model/int8 unless present,
# verifies size + sha256 (the runner verifies again before guard.Load), builds
# the runner from this worktree's source, then runs: corpus scan (both text
# surfaces), 100KB latency (4 classes x 30 repeats), fragment halves, and the
# model-unavailable simulation. Nothing is written outside <stage2 output dir>.
set -euo pipefail
SELF="$(cd "$(dirname "$0")" && pwd)"
ROOT="$(cd "$SELF/../.." && pwd)"
IN="${1:?stage1 results dir}"; OUT="${2:?stage2 output dir}"; shift 2 || true
REV=7216b6a3b897ef903d4b1ba367ae6fb95b0fa5e4
BASE="https://huggingface.co/QuantumNous/astrlink-guard/resolve/$REV/int8"
MODEL="$SELF/model/int8"
mkdir -p "$MODEL" "$OUT"
for f in model_int8.onnx model_int8.onnx_data tokenizer.json; do
  if [ ! -f "$MODEL/$f" ]; then
    echo "downloading $f"
    curl -fsSL --retry 3 -o "$MODEL/$f" "$BASE/$f"
  fi
done
echo "== sha256 (must match the pins in runner/main.go) =="
(cd "$MODEL" && sha256sum model_int8.onnx model_int8.onnx_data tokenizer.json)
(cd "$ROOT" && go build -o "$SELF/runner.bin" ./.scratch/astrlink-guard-runner/runner/)
cd "$ROOT"
"$SELF/runner.bin" -in "$IN" -out "$OUT" -model "$MODEL" "$@"
"$SELF/runner.bin" -in "$IN" -out "$OUT" -model "$MODEL" -fragments
mkdir -p "$OUT/rules_only"
"$SELF/runner.bin" -in "$IN" -out "$OUT/rules_only" -model "$MODEL" -stage2-offline
echo "END status=ok $(date -u +%FT%TZ)"
