#!/usr/bin/env bash
# Streams one chat through a local gateway to a real OpenAI-compatible provider, with a synthetic DNI (Spanish identity number) in it.
#
#   read -rs UPSTREAM_API_KEY && export UPSTREAM_API_KEY    # keeps the key out of the shell history
#   UPSTREAM_URL=https://provider.example/v1 UPSTREAM_MODEL=some-model scripts/smoke-real-upstream.sh
#
# The three values only come from the environment. The gateway gets them through pipes: they are never written to disk, never on a
# command line and never printed, which is why a failure shows status and error codes only. It costs up to three short requests.
set +x # nor by "bash -x"
set -euo pipefail
cd "$(dirname "$0")/.."

readonly DNI=12345678Z # the usual example number; belongs to nobody
readonly TEXT="Repeat the following sentence exactly, and write nothing else: The DNI of the customer is $DNI."

fail() { echo "FAIL  $*" >&2; exit 1; }
ok() { echo "ok    $*"; }

for name in UPSTREAM_URL UPSTREAM_MODEL UPSTREAM_API_KEY; do
  [ -n "${!name:-}" ] || fail "$name is not set"
done
for tool in go curl jq; do
  command -v "$tool" >/dev/null || fail "$tool is not installed"
done

work=$(mktemp -d)
gateway=
# shellcheck disable=SC2329 # the trap calls it
cleanup() {
  [ -z "$gateway" ] || { kill "$gateway" && wait "$gateway"; } 2>/dev/null || true
  rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 130' INT TERM

env -u UPSTREAM_URL -u UPSTREAM_MODEL -u UPSTREAM_API_KEY CGO_ENABLED=0 go build -o "$work/gateway" ./cmd/gateway

exec {token}< <(printf '%s' "$UPSTREAM_API_KEY")
exec {config}< <(jq -n --arg token "$token" '{
  version: "v1alpha1", name: "smoke",
  backends: [{name: "upstream", baseURL: env.UPSTREAM_URL, auth: "secret", tokenFile: $token, capabilities: ["chat"], models: {chat: env.UPSTREAM_MODEL}}]}')

data=127.0.0.1:${SMOKE_PORT:-18080}
admin=127.0.0.1:${SMOKE_ADMIN_PORT:-19090}
env -u UPSTREAM_URL -u UPSTREAM_MODEL -u UPSTREAM_API_KEY "$work/gateway" serve --listen "$data" --admin-listen "$admin" \
  --config "/dev/fd/$config" --secrets-dir /dev/fd --watch-interval 0 --drain-delay 0s >/dev/null 2>&1 &
gateway=$!
exec {token}<&- {config}<&-
for _ in $(seq 50); do
  kill -0 "$gateway" 2>/dev/null || fail "the gateway did not start: check that UPSTREAM_URL is an http(s) URL and that $data and $admin are free"
  if curl -fs --noproxy '*' -o /dev/null "http://$admin/readyz"; then ready=1; break; fi
  sleep 0.2
done
[ -n "${ready:-}" ] || fail "the gateway is not ready"
ok "the gateway is ready"

# header prints one response header in lower case.
header() { awk -v name="$1:" '/^$/ {exit} tolower($1) == name {print tolower($2)}' < <(printf '%s\n' "$response"); }

for attempt in 1 2 3; do # a model may not repeat the sentence at the first try
  # The answer names the model, so it stays in memory too. No here-strings: bash writes large ones to a temporary file.
  response=$(jq -nc --arg text "$TEXT" '{model: "topology-auto", stream: true, messages: [{role: "user", content: $text}]}' |
    curl -siN --noproxy '*' --max-time 120 -H 'Content-Type: application/json' -H 'Expect:' --data-binary @- "http://$data/v1/chat/completions" |
    tr -d '\r') || fail "the stream broke off"
  status=$(awk 'NR == 1 {print $2}' < <(printf '%s\n' "$response"))
  body=$(sed '1,/^$/d' < <(printf '%s\n' "$response"))
  if [ "$status" != 200 ]; then
    # The message of a provider can quote the key or the URL.
    code=$(jq -r '.error.code // .error.type // empty' < <(printf '%s\n' "$body") 2>/dev/null | tr -cd 'a-z_' | cut -c1-40) || true
    fail "HTTP $status ${code:-without an error code}"
  fi
  [[ $(header content-type) == text/event-stream* ]] || fail "the answer is not an event stream"
  [ "$(header x-topology-pii-redacted)" = true ] || fail "the DNI was not redacted"
  grep -qx 'data: \[DONE\]' < <(printf '%s\n' "$body") || fail "the stream has no [DONE]"
  answer=$(sed -n 's/^data: //p' < <(printf '%s\n' "$body") | sed '/^\[DONE\]$/d' | jq -rj '.choices[]?.delta.content // empty') || fail "an event is not valid JSON"
  [[ $answer != *"[PII:"* ]] || fail "a placeholder reached the client"
  if [[ $answer == *"$DNI"* ]]; then
    ok "HTTP 200, a complete event stream"
    ok "the DNI was redacted before the request left"
    ok "the answer of the model has the DNI back (attempt $attempt)"
    exit 0
  fi
done
fail "the model never repeated the sentence, so the way back is not proven. Everything else passed"
