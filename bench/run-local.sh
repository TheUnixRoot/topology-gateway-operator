#!/usr/bin/env bash
# Builds the gateway of this working tree, runs the three scenarios of the benchmark on loopback and writes bench/RESULTS_LOCAL.md.
# It takes about five minutes. RPS, DURATION, ROUNDS and RESULTS (the file to write) can be set in the environment.
set -euo pipefail
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=bench/common.sh
source "$ROOT/bench/common.sh"

RPS=${RPS:-100} DURATION=${DURATION:-8s} ROUNDS=${ROUNDS:-2} RESULTS=${RESULTS:-$ROOT/bench/RESULTS_LOCAL.md}
MOCK_PORT=18181 DATA_PORT=18182 ADMIN_PORT=18190 # the first is also in topology-config.yaml
[[ -r /proc/self/stat ]] || die "this script reads /proc and needs Linux"
for tool in go curl git sha256sum awk; do command -v "$tool" >/dev/null || die "$tool is missing"; done
port_free $MOCK_PORT $DATA_PORT $ADMIN_PORT

work=$(mktemp -d)
pids=()
cleanup() {
  if ((${#pids[@]})); then
    kill "${pids[@]}" 2>/dev/null || true
    wait "${pids[@]}" 2>/dev/null || true
  fi
  rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

head=$(machine) # before the build, which makes the machine busy
echo "building"
go -C "$ROOT" build -trimpath -ldflags "-s -w -X main.version=bench" -o "$work/" ./cmd/gateway ./bench/cmd/bench ./bench/cmd/mock-upstream

"$work/mock-upstream" --listen 127.0.0.1:$MOCK_PORT 2>"$work/mock.log" &
pids+=($!)
wait_for http://127.0.0.1:$MOCK_PORT/healthz "${pids[0]}" || { cat "$work/mock.log" >&2; die "the mock did not start"; }
mkdir "$work/secrets"
"$work/gateway" serve --config "$ROOT/bench/topology-config.yaml" --secrets-dir "$work/secrets" --watch-interval 0 \
  --listen 127.0.0.1:$DATA_PORT --admin-listen 127.0.0.1:$ADMIN_PORT --drain-delay 0 2>"$work/gateway.log" &
pids+=($!)
wait_for http://127.0.0.1:$ADMIN_PORT/readyz "${pids[1]}" || { cat "$work/gateway.log" >&2; die "the gateway did not start"; }

commands=""
measure() {
  commands+="bench $*"$'\n'
  "$work/bench" --target http://127.0.0.1:$DATA_PORT --baseline http://127.0.0.1:$MOCK_PORT --target-pid "${pids[1]}" --config "$ROOT/bench/topology-config.yaml" \
    --markdown "$work/section.md" "$@" || { cat "$work/section.md" >&2; tail -n 20 "$work/gateway.log" >&2; die "the run failed"; }
  cat "$work/section.md" >>"$work/body.md"
}
load=(--rps "$RPS" --duration "$DURATION" --warmup 2s --rounds "$ROUNDS")
measure --scenario passthrough "${load[@]}"
measure --scenario production-hotpath "${load[@]}"
# The other two APIs, shorter: their pipeline is the same.
measure --scenario production-hotpath --api responses --rps "$RPS" --duration 4s --warmup 1s --rounds 2
measure --scenario production-hotpath --api messages --rps "$RPS" --duration 4s --warmup 1s --rounds 2
measure --scenario finops-privacy-corpus --rps 50
counters=$(curl -fsS http://127.0.0.1:$ADMIN_PORT/metrics | awk '
  /^topology_gateway_requests_total/ {r += $2}
  /^topology_gateway_pii_redactions_total/ {p += $2}
  /^topology_gateway_card_activations_total/ {c += $2}
  END {printf "%d requests, %d redacted values, %d cards", r, p, c}')

{
  cat <<TEXT
# Local results

Written by \`bench/run-local.sh\`. Every figure was measured by that run; nothing is copied from elsewhere. Read [README.md](README.md) for
the method and its limits before you compare anything.

$head

**LiteLLM was not measured in this run**, so there is no figure of it here. [\`run-vs-litellm.sh\`](run-vs-litellm.sh) measures both proxies
with the same schedule, mock and CPU limits on a machine with Docker.

The generator, the gateway and the mock upstream shared this machine and talked over loopback. The mock takes 20 ms to the first token and
2 ms for each of the others, so an answer of 128 tokens takes 274 ms without a gateway. The whole pipeline of the gateway is on in every
scenario, also in passthrough.

TEXT
  cat "$work/body.md"
  cat <<TEXT
## Reproduce

\`bench/run-local.sh\` starts \`mock-upstream\` and \`gateway serve --config bench/topology-config.yaml\`, and then runs the following, each with
\`--target\`, \`--baseline\`, \`--target-pid\` and \`--config\`:

\`\`\`
$commands\`\`\`

Prometheus counters of the gateway at the end, warm-up included: $counters.
TEXT
} >"$work/results.md"
cp "$work/results.md" "$RESULTS"
echo "written: $RESULTS"
