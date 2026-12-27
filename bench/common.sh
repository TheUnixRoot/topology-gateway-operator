# shellcheck shell=bash
# Shared by run-local.sh and run-vs-litellm.sh.

die() { echo "error: $*" >&2; exit 1; }

# wait_for <url> <pid or ""> waits until something answers, and fails at once when the process that should is gone. Without that
# check, an old server on the same port would be measured instead.
wait_for() {
  local i
  for ((i = 0; i < 600; i++)); do
    if [[ -n $2 ]] && ! kill -0 "$2" 2>/dev/null; then return 1; fi
    if curl -fsS -o /dev/null --max-time 2 "$1" 2>/dev/null; then
      [[ -z $2 ]] || kill -0 "$2" 2>/dev/null
      return
    fi
    sleep 0.2
  done
  return 1
}

# port_free <port>...
port_free() {
  local p
  for p in "$@"; do
    if (exec 3<>"/dev/tcp/127.0.0.1/$p") 2>/dev/null; then die "port $p of 127.0.0.1 is in use"; fi
  done
}

# machine prints the table that every results file begins with.
machine() {
  local commit cpu busy cores
  commit=$(git -C "$ROOT" rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
  if [[ -n $(git -C "$ROOT" status --porcelain 2>/dev/null) ]]; then commit+=" with uncommitted changes"; fi
  cpu=$(sed -n 's/^model name[[:space:]]*: //p' /proc/cpuinfo | head -n 1)
  busy=$(cut -d ' ' -f 1 /proc/loadavg)
  cores=$(nproc)
  cat <<TABLE
| | |
|---|---|
| Date | $(date -u +%Y-%m-%dT%H:%M:%SZ) |
| Machine | ${cpu:-$(uname -m)}, $cores cores, $(awk '/^MemTotal/ {printf "%.1f", $2 / 1048576}' /proc/meminfo) GiB, Linux $(uname -r) |
| Load average before the run | $busy |
| Commit | $commit |
| Go | $(go -C "$ROOT" env GOVERSION) |
| topology-config.yaml | SHA-256 $(sha256sum "$ROOT/bench/topology-config.yaml" | cut -c 1-16)... |
TABLE
  if awk -v b="$busy" -v c="$cores" 'BEGIN {exit !(b > c / 4)}'; then
    printf '\n**Provisional:** other work was running on this machine. Repeat the run on an idle one before you use the figures.\n'
  fi
}
