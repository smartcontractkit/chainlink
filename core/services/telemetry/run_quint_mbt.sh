#!/usr/bin/env bash
set -euo pipefail

# Generate fresh Quint traces, replay them against DomainManager, and run the
# negative control. QUINT_TRACES and QUINT_SEED may be overridden for nightly runs.
repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/../../.." && pwd)"
traces="${QUINT_TRACES:-1000}"
seed="${QUINT_SEED:-19715}"
max_samples="${QUINT_MAX_SAMPLES:-10000}"
# No dot in the directory name: Quint 0.35.0 rewrites the first dot in the whole
# output path when numbering ITF traces.
tmp="$(mktemp -d "${TMPDIR:-/tmp}/telemetry-quint-mbt-XXXXXX")"
trap 'rm -rf "$tmp"' EXIT

cd "$repo_root"
npm ci --prefix core/services/telemetry --ignore-scripts --no-audit --no-fund
core/services/telemetry/node_modules/.bin/quint run core/services/telemetry/telemetry_manager.qnt \
  --mbt \
  --n-traces="$traces" \
  --max-samples="$max_samples" \
  --max-steps=15 \
  --invariant=safety \
  --seed="$seed" \
  --out-itf="$tmp/trace.itf.json" \
  --verbosity=1

TELEMETRY_MBT_TRACE_GLOB="$tmp/*.itf.json" \
  go test ./core/services/telemetry -run 'ModelBasedTraces' -count=1 -v
