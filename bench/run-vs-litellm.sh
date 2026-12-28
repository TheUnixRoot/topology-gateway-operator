#!/usr/bin/env bash
# Measures the gateway of this working tree and the official LiteLLM image one after the other: same mock upstream, same timetable, same
# CPU and memory limits, in the order topology, litellm, litellm, topology. Writes bench/RESULTS_VS_LITELLM.md. Linux with Docker only.
# RPS, DURATION, WARMUP, ROUNDS, CPUS, MEMORY, LITELLM_WORKERS, APIS and RESULTS can be set in the environment.
set -euo pipefail
ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
# shellcheck source=bench/common.sh
source "$ROOT/bench/common.sh"

export CPUS=${CPUS:-2} MEMORY=${MEMORY:-4g}
export LITELLM_WORKERS=${LITELLM_WORKERS:-$(awk -v c="$CPUS" 'BEGIN {n = int(c); print (n < 1 ? 1 : n)}')}
RPS=${RPS:-50} DURATION=${DURATION:-30s} WARMUP=${WARMUP:-10s} ROUNDS=${ROUNDS:-2} APIS=${APIS:-chat} RESULTS=${RESULTS:-$ROOT/bench/RESULTS_VS_LITELLM.md}
declare -A port=([topology]=18182 [litellm]=18183) health=([topology]=http://127.0.0.1:18190/readyz [litellm]=http://127.0.0.1:18183/health/liveliness)

[[ -r /proc/self/stat ]] || die "this script reads /proc and needs Linux"
for tool in go curl git sha256sum awk docker; do command -v "$tool" >/dev/null || die "$tool is missing"; done
docker info >/dev/null 2>&1 || die "the Docker daemon does not answer"
port_free 18181 18182 18183 18190

work=$(mktemp -d)
export MOCK_BINARY=$work/mock-upstream
compose() { docker compose -f "$ROOT/bench/docker-compose.bench.yml" "$@"; }
cleanup() {
  compose down --timeout 5 >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

CGO_ENABLED=0 go -C "$ROOT" build -trimpath -ldflags "-s -w" -o "$work/" ./bench/cmd/bench ./bench/cmd/mock-upstream
chmod 755 "$work" # the mock runs as another user
compose build topology
compose pull mock litellm
sleep 5
head=$(machine)
compose up -d mock
wait_for http://127.0.0.1:18181/healthz "" || die "the mock did not start"

run=0
measure() { # measure <service>
  local api
  run=$((run + 1))
  compose up -d "$1"
  wait_for "${health[$1]}" "" || { compose logs --tail 30 "$1" >&2; die "$1 did not start"; }
  for api in $APIS; do
    "$work/bench" --name "$1, run $run" --scenario passthrough --api "$api" --target "http://127.0.0.1:${port[$1]}" --target-container "bench-$1" \
      --rps "$RPS" --duration "$DURATION" --warmup "$WARMUP" --rounds "$ROUNDS" --markdown "$work/section.md" --json "$work/$run-$1-$api.json" ||
      { cat "$work/section.md" >&2; compose logs --tail 30 "$1" >&2; die "the run failed"; }
    cat "$work/section.md" >>"$work/body.md"
  done
  compose rm --stop --force "$1" >/dev/null # an idle proxy must not take time from the other
}
for service in topology litellm litellm topology; do measure "$service"; done

{
  cat <<TEXT
# Topology Gateway and LiteLLM

Written by \`bench/run-vs-litellm.sh\`. Every figure was measured by that run. Read [README.md](README.md) for the method and for what this
comparison leaves out.

$head

Limits of each proxy: $CPUS CPUs, $MEMORY of memory. LiteLLM: \`$(compose config --images litellm)\`, $LITELLM_WORKERS workers.
$RPS requests per second, $ROUNDS rounds of $DURATION in each of two runs per proxy.

TEXT
  cat "$work/body.md"
} >"$work/results.md"
cp "$work/results.md" "$RESULTS"
mkdir -p "$ROOT/bin/bench-vs-litellm" # ignored by git
cp "$work"/*.json "$ROOT/bin/bench-vs-litellm/"
echo "written: $RESULTS, and the full results as JSON to bin/bench-vs-litellm"
