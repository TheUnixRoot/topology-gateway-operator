#!/usr/bin/env bash
# End-to-end test: builds the images, starts an ephemeral kind cluster, installs the chart, applies the three samples against mock
# upstreams, a mock identity provider and a mock Prometheus, and checks the behaviour with real HTTP requests. Prints one PASS or FAIL line per check.
#
#   KEEP_CLUSTER=1     keep the cluster, for debugging
#   SKIP_BUILD=1       use images that already exist locally
#   EXTRA_CA_FILE=...  PEM bundle of a TLS-intercepting proxy, for the image builds
#   KIND_NODE_IMAGE, CLUSTER_NAME, GATEWAY_IMG, OPERATOR_IMG, MOCK_IMG, PORT_BASE
# shellcheck disable=SC2016 # the variables inside single quotes belong to jq
set -euo pipefail

ROOT=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
export PATH="$ROOT/bin:$PATH"
CLUSTER_NAME=${CLUSTER_NAME:-topology-e2e}
KIND_NODE_IMAGE=${KIND_NODE_IMAGE:-kindest/node:v1.34.0}
GATEWAY_IMG=${GATEWAY_IMG:-ghcr.io/theunixroot/topology-gateway:latest}
OPERATOR_IMG=${OPERATOR_IMG:-ghcr.io/theunixroot/topology-gateway-operator:latest}
MOCK_IMG=${MOCK_IMG:-ghcr.io/theunixroot/topology-gateway-e2e-mock:latest}
KEEP_CLUSTER=${KEEP_CLUSTER:-0}
SKIP_BUILD=${SKIP_BUILD:-0}
EXTRA_CA_FILE=${EXTRA_CA_FILE:-}
PORT_BASE=${PORT_BASE:-18080}

SYSTEM_NS=topology-system
MOCK_NS=mocks
QUICK_NS=quickstart
FULL_NS=full-system
SSO_NS=enterprise

WORK=$(mktemp -d)
export KUBECONFIG="$WORK/kubeconfig" # never touches the kubeconfig of the user
export NO_PROXY="${NO_PROXY:+$NO_PROXY,}127.0.0.1,localhost" no_proxy="${no_proxy:+$no_proxy,}127.0.0.1,localhost"
FORWARDS=()
CLUSTER_CREATED=0
PASSED=0
FAILED=0
BODY="$WORK/body" HEADERS="$WORK/headers" STATUS=000

# ---------------------------------------------------------------- output and lifecycle

log() { printf '\n==> %s\n' "$*"; }
die() { printf 'error: %s\n' "$*" >&2; exit 1; }

diagnostics() {
  log "diagnostics"
  kubectl get nodes,pods,deployments,cronjobs,jobs,pvc -A -o wide || true
  kubectl get topology -A || true
  kubectl get topologygateways -A -o json | jq '.items[] | {name: .metadata.name, status}' || true
  kubectl get events -A --sort-by=.lastTimestamp | tail -n 60 || true
  local ns pod
  for ns in "$SYSTEM_NS" "$QUICK_NS" "$FULL_NS" "$SSO_NS"; do
    for pod in $(kubectl -n "$ns" get pods -o name 2>/dev/null); do
      printf -- '--- logs %s %s\n' "$ns" "$pod"
      kubectl -n "$ns" logs "$pod" --all-containers --tail=60 || true
      kubectl -n "$ns" logs "$pod" --all-containers --tail=30 --previous 2>/dev/null || true
    done
  done
}

cleanup() {
  local code=$? pid
  trap - EXIT INT TERM
  set +e
  if ((code != 0 && CLUSTER_CREATED)); then diagnostics; fi
  for pid in ${FORWARDS[@]+"${FORWARDS[@]}"}; do kill "$pid" 2>/dev/null; done
  if [[ $KEEP_CLUSTER == 1 ]]; then
    echo "cluster kept: kind export kubeconfig --name $CLUSTER_NAME; kind delete cluster --name $CLUSTER_NAME"
  elif ((CLUSTER_CREATED)); then
    kind delete cluster --name "$CLUSTER_NAME"
  fi
  rm -rf "$WORK"
  exit "$code"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# check NAME COMMAND...: one line per check. A failure is counted and the test goes on.
check() {
  local name=$1
  shift
  if "$@"; then
    PASSED=$((PASSED + 1))
    printf 'PASS  %s\n' "$name"
  else
    FAILED=$((FAILED + 1))
    printf 'FAIL  %s\n' "$name"
    printf '      last response: %s %s\n' "$STATUS" "$(head -c 600 "$BODY" 2>/dev/null | tr '\n' ' ')"
    printf '      %s\n' "$(grep -i '^x-topology' "$HEADERS" 2>/dev/null | tr -d '\r' | tr '\n' ' ')"
  fi
}

# poll SECONDS COMMAND...: repeats a command until it succeeds or the time is over.
poll() {
  local deadline=$((SECONDS + $1))
  shift
  until "$@"; do
    ((SECONDS < deadline)) || return 1
    sleep 1
  done
}

# ---------------------------------------------------------------- HTTP

# forward NAMESPACE SERVICE LOCAL REMOTE keeps a port-forward alive: kubectl gives up whenever its pod goes away.
forward() {
  (
    child=
    trap '[[ -n $child ]] && kill "$child" 2>/dev/null; exit 0' TERM INT
    while :; do
      kubectl -n "$1" port-forward "service/$2" "$3:$4" >/dev/null 2>&1 &
      child=$!
      wait "$child" || true
      sleep 0.5
    done
  ) &
  FORWARDS+=("$!")
}

# http METHOD URL [BODY] [curl options...] fills STATUS, $BODY and $HEADERS. Only failures of the connection are retried.
# Every call is a session of its own, so that polling does not trip the loop guard.
http() {
  local method=$1 url=$2 data=${3:-} deadline=$((SECONDS + 90))
  shift $(($# < 3 ? $# : 3))
  local args=(--silent --show-error --noproxy '*' --max-time 60 --request "$method" --output "$BODY" --dump-header "$HEADERS"
    --write-out '%{http_code}' --header "X-Session-Id: $RANDOM-$RANDOM-$RANDOM")
  if [[ -n $data ]]; then args+=(--header 'Content-Type: application/json' --data-binary "$data"); fi
  while :; do
    : >"$BODY"
    : >"$HEADERS"
    if STATUS=$(curl "${args[@]}" "$@" "$url" 2>"$WORK/curl.err"); then return 0; fi
    STATUS=000
    ((SECONDS < deadline)) || {
      cat "$WORK/curl.err" >&2
      return 0
    }
    sleep 1
  done
}

status_is() { [[ $STATUS == "$1" ]]; }
json() { jq -e "$@" "$BODY" >/dev/null 2>&1; }
header() { grep -i "^$1:" "$HEADERS" | tail -n 1 | cut -d: -f2- | tr -d '\r' | sed 's/^ *//'; }
header_is() { [[ $(header "$1") == "$2" ]]; }
quick() { http "$1" "http://127.0.0.1:$QUICK_PORT$2" "${3:-}"; }
quick_admin() { http "$1" "http://127.0.0.1:$QUICK_ADMIN_PORT$2" "${3:-}"; }
full() { http "$1" "http://127.0.0.1:$FULL_PORT$2" "${3:-}" --header "Authorization: Bearer $CLIENT_KEY"; }
full_admin() { http "$1" "http://127.0.0.1:$FULL_ADMIN_PORT$2" "${3:-}" --header "Authorization: Bearer $ADMIN_KEY"; }

# chat TEXT [STREAM] [MODEL] prints a request body.
chat() {
  jq -nc --arg text "$1" --argjson stream "${2:-false}" --arg model "${3:-auto}" '{$model, $stream, messages: [{role: "user", content: $text}]}'
}
# sse_text prints the text of the stream in $BODY.
sse_text() { sed -n 's/^data: //p' "$BODY" | tr -d '\r' | grep -v '^\[DONE\]' | jq -rj '.choices[]?.delta.content // empty'; }

# mock NAME METHOD PATH talks to a mock; its answer goes to $WORK/mock and leaves the last gateway response alone.
mock() {
  local port=$LOCAL_MOCK_PORT
  if [[ $1 == frontier ]]; then port=$FRONTIER_MOCK_PORT; fi
  if [[ $1 == corp ]]; then port=$CORP_MOCK_PORT; fi
  poll 90 curl --silent --fail --noproxy '*' --max-time 20 --request "$2" --output "$WORK/mock" "http://127.0.0.1:$port$3"
}
reset_mocks() { mock local DELETE /__log && mock frontier DELETE /__log; }
# upstream NAME JQ-FILTER evaluates a filter on the log of a mock.
upstream() {
  mock "$1" GET /__log || return 1
  shift
  jq -e "$@" "$WORK/mock" >/dev/null 2>&1
}
no_calls() { upstream "$1" --arg path "$2" 'map(select(.path == $path)) | length == 0'; }

# ---------------------------------------------------------------- Kubernetes

# endpoint NAMESPACE GATEWAY FIELD prints "service port" from the status of the gateway.
endpoint() {
  local url
  url=$(kubectl -n "$1" get topologygateway "$2" -o jsonpath="{.status.$3}")
  url=${url#*://}
  url=${url%%/*}
  [[ $url == *:* ]] || die "status.$3 of $2 is not host:port"
  printf '%s %s\n' "${url%%.*}" "${url##*:}"
}

# pods NAMESPACE GATEWAY prints the names of the data-plane pods that are not being deleted.
pods() {
  local service selector
  read -r service _ < <(endpoint "$1" "$2" endpoint)
  selector=$(kubectl -n "$1" get service "$service" -o json | jq -r '.spec.selector | to_entries | map("\(.key)=\(.value)") | join(",")')
  kubectl -n "$1" get pods -l "$selector" -o json | jq -r '.items[] | select(.metadata.deletionTimestamp == null) | .metadata.name' | sort
}

field() { kubectl -n "$1" get "$2" -o jsonpath="$3"; }
gateway_ready() { kubectl -n "$1" wait --for=condition=Ready "topologygateway/$2" --timeout="${3:-240s}" >/dev/null; }
# condition_is NAMESPACE OBJECT TYPE VALUE
condition_is() { [[ $(field "$1" "$2" "{.status.conditions[?(@.type==\"$3\")].status}") == "$4" ]]; }
sha() { printf '%s' "$1" | sha256sum | cut -d' ' -f1; }
random_token() { od -An -N16 -tx1 /dev/urandom | tr -d ' \n'; }

for tool in docker kind helm kubectl jq curl sha256sum; do
  command -v "$tool" >/dev/null || die "$tool is not installed"
done

# ---------------------------------------------------------------- images

build() { # build IMAGE CONTEXT [docker options...]
  local image=$1 context=$2 args=(--provenance=false)
  shift 2
  if [[ -n $EXTRA_CA_FILE ]]; then
    args+=(--network=host --secret "id=extra-ca,src=$EXTRA_CA_FILE" --build-arg HTTPS_PROXY --build-arg HTTP_PROXY --build-arg NO_PROXY)
  fi
  docker build "${args[@]}" "$@" -t "$image" "$context"
}

if [[ $SKIP_BUILD != 1 ]]; then
  log "building the images"
  VERSION=$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || echo e2e)
  build "$GATEWAY_IMG" "$ROOT" -f "$ROOT/Dockerfile.gateway" --build-arg "VERSION=$VERSION"
  build "$OPERATOR_IMG" "$ROOT" -f "$ROOT/Dockerfile.operator" --build-arg "VERSION=$VERSION"
  build "$MOCK_IMG" "$ROOT/hack/e2e-mock"
fi

# ---------------------------------------------------------------- cluster

log "creating the cluster $CLUSTER_NAME"
if [[ $'\n'$(kind get clusters 2>/dev/null)$'\n' == *$'\n'"$CLUSTER_NAME"$'\n'* ]]; then
  die "the cluster $CLUSTER_NAME already exists: kind delete cluster --name $CLUSTER_NAME"
fi
# restrict_oom_score_adj is needed inside unprivileged containers and harmless elsewhere.
cat >"$WORK/kind.yaml" <<'YAML'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
  - |-
    [plugins."io.containerd.cri.v1.runtime"]
      restrict_oom_score_adj = true
    [plugins."io.containerd.grpc.v1.cri"]
      restrict_oom_score_adj = true
YAML
CLUSTER_CREATED=1
# The nodes only run images that are loaded below, so a proxy of the host must not leak into the control plane.
env -u HTTP_PROXY -u HTTPS_PROXY -u http_proxy -u https_proxy \
  kind create cluster --name "$CLUSTER_NAME" --image "$KIND_NODE_IMAGE" --config "$WORK/kind.yaml" --wait 180s
kind load docker-image --name "$CLUSTER_NAME" "$GATEWAY_IMG" "$OPERATOR_IMG" "$MOCK_IMG"

log "installing the chart"
kubectl create namespace "$SYSTEM_NS"
kubectl create namespace "$MOCK_NS"
kubectl create namespace "$QUICK_NS"
kubectl create namespace "$FULL_NS"
kubectl create namespace "$SSO_NS"
# Everything the project runs must satisfy the strictest Pod Security level.
kubectl label namespace "$SYSTEM_NS" "$MOCK_NS" "$QUICK_NS" "$FULL_NS" "$SSO_NS" pod-security.kubernetes.io/enforce=restricted >/dev/null
helm upgrade --install tgo "$ROOT/charts/topology-gateway-operator" --namespace "$SYSTEM_NS" --wait --timeout 180s \
  --set "image.repository=${OPERATOR_IMG%:*},image.tag=${OPERATOR_IMG##*:}" \
  --set "gatewayImage.repository=${GATEWAY_IMG%:*},gatewayImage.tag=${GATEWAY_IMG##*:}"

log "deploying the mocks"
CORP_URL=http://mock-corp.$MOCK_NS.svc.cluster.local:8080 # identity provider and Prometheus
ISSUER_URL=$CORP_URL/idp
for name in mock-local mock-frontier mock-corp; do
  kubectl -n "$MOCK_NS" apply -f - <<YAML
apiVersion: apps/v1
kind: Deployment
metadata:
  name: $name
spec:
  selector:
    matchLabels: {app: $name}
  template:
    metadata:
      labels: {app: $name}
    spec:
      automountServiceAccountToken: false
      terminationGracePeriodSeconds: 1
      securityContext:
        runAsNonRoot: true
        seccompProfile: {type: RuntimeDefault}
      containers:
        - name: mock
          image: $MOCK_IMG
          imagePullPolicy: IfNotPresent
          env:
            - {name: MOCK_NAME, value: $name}
            - {name: MOCK_ISSUER, value: "$ISSUER_URL"}
          ports:
            - {name: http, containerPort: 8080}
          readinessProbe:
            httpGet: {path: /healthz, port: http}
            periodSeconds: 2
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities: {drop: [ALL]}
---
apiVersion: v1
kind: Service
metadata:
  name: $name
spec:
  selector: {app: $name}
  ports:
    - {name: http, port: 8080, targetPort: http}
YAML
done
kubectl -n "$MOCK_NS" rollout status deployment/mock-local deployment/mock-frontier deployment/mock-corp --timeout=120s
LOCAL_MOCK_PORT=$PORT_BASE FRONTIER_MOCK_PORT=$((PORT_BASE + 1)) CORP_MOCK_PORT=$((PORT_BASE + 6))
forward "$MOCK_NS" mock-local "$LOCAL_MOCK_PORT" 8080
forward "$MOCK_NS" mock-frontier "$FRONTIER_MOCK_PORT" 8080
forward "$MOCK_NS" mock-corp "$CORP_MOCK_PORT" 8080
LOCAL_URL=http://mock-local.$MOCK_NS.svc.cluster.local:8080/v1
FRONTIER_URL=http://mock-frontier.$MOCK_NS.svc.cluster.local:8080/v1

# Random credentials: whatever shows up outside of a Secret is a leak and not a coincidence.
TOKEN_OLD=tok-$(random_token) TOKEN_NEW=tok-$(random_token)
FRONTIER_TOKEN=tok-$(random_token) IMAGES_TOKEN=tok-$(random_token) DECISIONS_TOKEN=tok-$(random_token)
CLIENT_KEY=key-$(random_token) ADMIN_KEY=key-$(random_token)
ANTHROPIC_TOKEN=tok-$(random_token) OPENAI_TOKEN=tok-$(random_token)

DNI=12345678Z
IBAN="ES91 2100 0418 4502 0005 1332"
EMAIL=jane.doe@example.com
PII_TEXT="My ID is $DNI, my IBAN is $IBAN and my e-mail is $EMAIL. Please confirm them."
ART9_TEXT="My son was diagnosed with epilepsy"
BILLING_TEXT="I was charged twice on my invoice and I want a refund. My ID is $DNI."
PLATFORM_TEXT="Why is the pod of my Kubernetes deployment in CrashLoopBackOff?"

# ---------------------------------------------------------------- sample 01: URL + token

log "sample 01: quickstart"
sed -e "s#https://llm.example.com/v1#$FRONTIER_URL#" -e "s/replace-me/$TOKEN_OLD/" "$ROOT/config/samples/01-quickstart-url-token.yaml" |
  kubectl -n "$QUICK_NS" apply -f -
check "quickstart: gateway is Ready" gateway_ready "$QUICK_NS" quickstart
QUICK_PORT=$((PORT_BASE + 2)) QUICK_ADMIN_PORT=$((PORT_BASE + 3))
read -r service port < <(endpoint "$QUICK_NS" quickstart endpoint)
forward "$QUICK_NS" "$service" "$QUICK_PORT" "$port"
read -r service port < <(endpoint "$QUICK_NS" quickstart adminEndpoint)
forward "$QUICK_NS" "$service" "$QUICK_ADMIN_PORT" "$port"

reset_mocks
quick POST /v1/chat/completions "$(chat "Say hello to the team")"
check "quickstart: chat JSON answers 200" status_is 200
check "quickstart: chat JSON carries the answer of the model" json '.choices[0].message.content == "Say hello to the team"'
check "quickstart: X-Topology-Backend names the backend" header_is X-Topology-Backend llm
check "quickstart: X-Topology-Config-Hash matches the status" header_is X-Topology-Config-Hash "$(field "$QUICK_NS" topologygateway/quickstart '{.status.configHash}')"
check "quickstart: the upstream got the token of the Secret" upstream frontier --arg sha "$(sha "Bearer $TOKEN_OLD")" 'length == 1 and .[0].authorizationSHA256 == $sha'

reset_mocks
quick POST /v1/chat/completions "$(chat "$PII_TEXT" true)"
sse_text >"$WORK/stream.txt" || true
originals_restored() { [[ $(cat "$WORK/stream.txt") == "$PII_TEXT" ]]; }
check "quickstart: chat SSE answers 200" status_is 200
check "quickstart: the client reads the original PII in the stream" originals_restored
check "quickstart: the stream ends with [DONE]" grep -q '^data: \[DONE\]' "$BODY"
check "quickstart: X-Topology-PII-Redacted is true" header_is X-Topology-PII-Redacted true
check "quickstart: the upstream only saw markers" upstream frontier --arg dni "$DNI" --arg iban "$IBAN" --arg email "$EMAIL" \
  'length == 1 and (.[0].body | (contains("[PII:ES_DNI_") and contains("[PII:IBAN_") and contains("[PII:EMAIL_")
    and (contains($dni) or contains($iban) or contains($email) | not)))'

reset_mocks
quick POST /v1/chat/completions "$(chat "$ART9_TEXT")"
check "quickstart: Art. 9 data is refused with 451" status_is 451
check "quickstart: Art. 9 data caused no upstream call" upstream frontier 'length == 0'

quick_admin GET /api/v1/status
check "quickstart: admin API answers on /api/v1/status" json 'type == "object"'
quick_admin GET /api/v1/openapi.json
check "quickstart: admin API publishes its OpenAPI document" json '.openapi | startswith("3.")'

log "token rotation"
pods "$QUICK_NS" quickstart >"$WORK/pods.old"
kubectl -n "$QUICK_NS" patch secret llm-token --type=merge -p "{\"stringData\":{\"token\":\"$TOKEN_NEW\"}}" >/dev/null
all_replaced() {
  pods "$QUICK_NS" quickstart >"$WORK/pods.new"
  [[ -s $WORK/pods.new && -z $(comm -12 "$WORK/pods.old" "$WORK/pods.new") ]] && gateway_ready "$QUICK_NS" quickstart 1s 2>/dev/null
}
check "rotation: a new token replaces every pod" poll 240 all_replaced
reset_mocks
quick POST /v1/chat/completions "$(chat "Hello again")"
check "rotation: chat still answers 200" status_is 200
check "rotation: the upstream gets the new token" upstream frontier --arg sha "$(sha "Bearer $TOKEN_NEW")" 'length == 1 and .[0].authorizationSHA256 == $sha'

# ---------------------------------------------------------------- sample 02: the full system

log "sample 02: full system"
# In-cluster URLs become the local mock and public ones the frontier mock. Equal ends open the off-peak window all day.
sed -E -e "s#baseURL: http://.*#baseURL: $LOCAL_URL#" -e "s#baseURL: https://.*#baseURL: $FRONTIER_URL#" \
  -e "s/replace-me-frontier-token/$FRONTIER_TOKEN/" -e "s/replace-me-images-token/$IMAGES_TOKEN/" -e "s/replace-me-decisions-token/$DECISIONS_TOKEN/" \
  -e "s/replace-me-client-key/$CLIENT_KEY/" -e "s/replace-me-admin-key/$ADMIN_KEY/" -e 's/windowUTC: .*/windowUTC: "00:00-00:00"/' \
  "$ROOT/config/samples/02-full-system0-system1-system2.yaml" >"$WORK/full.yaml"
if grep -qE 'replace-me|example\.com/v1' "$WORK/full.yaml"; then die "sample 02 has placeholders this script does not know"; fi
kubectl -n "$FULL_NS" apply -f "$WORK/full.yaml"
check "full: gateway is Ready" gateway_ready "$FULL_NS" full-system
check "full: batch store is Ready" poll 180 condition_is "$FULL_NS" topologygateway/full-system BatchStoreReady True
FULL_PORT=$((PORT_BASE + 4)) FULL_ADMIN_PORT=$((PORT_BASE + 5))
read -r service port < <(endpoint "$FULL_NS" full-system endpoint)
forward "$FULL_NS" "$service" "$FULL_PORT" "$port"
read -r service port < <(endpoint "$FULL_NS" full-system adminEndpoint)
forward "$FULL_NS" "$service" "$FULL_ADMIN_PORT" "$port"

http POST "http://127.0.0.1:$FULL_PORT/v1/chat/completions" "$(chat hello)"
check "full: a request without key gets 401" status_is 401
http GET "http://127.0.0.1:$FULL_ADMIN_PORT/api/v1/status"
check "full: the admin API without key gets 401" status_is 401
full_admin GET /api/v1/status
check "full: the admin API accepts its key" status_is 200

preview_semantic() {
  full POST /v1/chat/routing-preview "$(chat "$BILLING_TEXT")"
  status_is 200 && json '.routingMode == "semantic"'
}
reset_mocks
check "preview: routes with embeddings" poll 90 preview_semantic
check "preview: domain and subdomain" json '.domain == "customer-support" and .subdomain == "billing"'
check "preview: backend, tier and adapter" json '.backend == "local-llm" and .tier == "base" and .lora == "support-tone"'
check "preview: both cards are selected" json '[.cards[].name] | sort == ["company-facts", "refund-policy"]'
check "preview: reports the redaction" json '.guard.piiRedacted == true'
check "preview: never calls a language model" no_calls local /v1/chat/completions
check "preview: embeddings only saw redacted text" upstream local --arg dni "$DNI" 'length > 0 and (map(.body | contains($dni)) | any | not)'

reset_mocks
full POST /v1/chat/completions "$(chat "$BILLING_TEXT")"
check "chat: PII comes back rehydrated" json --arg text "$BILLING_TEXT" '.choices[0].message.content == $text'
check "chat: X-Topology-Domain" header_is X-Topology-Domain customer-support
check "chat: X-Topology-Subdomain" header_is X-Topology-Subdomain billing
check "chat: X-Topology-LoRA" header_is X-Topology-LoRA support-tone
check "chat: X-Topology-Cards" header_is X-Topology-Cards company-facts,refund-policy
check "chat: the backend got adapter, identity and cards in order" upstream local 'map(select(.path == "/v1/chat/completions"))
  | length == 1 and .[0].lora == "support-tone-v3"
  and (.[0].body | fromjson | .messages[0].content
    | [index("You are the assistant of Example Shop"), index("Example Shop sells"), index("Refunds are paid")]
    | all(. != null) and . == sort)'
check "chat: the key of the client is not forwarded" upstream local 'length > 0 and (map(.authorizationSent) | any | not)'

reset_mocks
full POST /v1/chat/completions "$(chat "$ART9_TEXT")"
check "Art. 9: served by the local backend" header_is X-Topology-Backend local-llm
check "Art. 9: answers 200" status_is 200
check "Art. 9: nothing reached a remote backend" upstream frontier 'length == 0'

reset_mocks
full POST /v1/systemone "$(jq -nc '{state: "The parcel arrived broken and the customer is angry", questions: {
  urgent: {type: "noul", instructions: "Does the customer need an answer today?"},
  team: {type: "choice", instructions: "Which team handles it?", criteria: {billing: "Money", shipping: "Parcels"}}}}')"
check "System 1: answers every question" json '.answers.urgent.noul == 0.9 and (.answers.team.choice | IN("billing", "shipping"))'
check "System 1: goes to the decision backend" header_is X-Topology-Backend system-one
check "System 1: with its own token" upstream frontier --arg sha "$(sha "Bearer $DECISIONS_TOKEN")" 'map(select(.path == "/v1/systemone")) | length == 1 and .[0].authorizationSHA256 == $sha'

reset_mocks
full POST /v1/images/generations '{"prompt": "a desk next to a window", "num_inference_steps": 500}'
check "images: returns a PNG" json '.data[0].b64_json | startswith("iVBORw0KGgo")'
check "images: size default and step cap" upstream frontier 'map(select(.path == "/v1/images/generations")) | length == 1
  and (.[0].body | fromjson | .size == "1024x1024" and ((.num_inference_steps // 0) <= 28))'

log "off-peak batch"
reset_mocks
full POST /v1/batch/tasks "$(jq -nc --argjson body "$(chat "$BILLING_TEXT")" '{endpoint: "chat", body: $body}')"
check "batch: the task is accepted" status_is 202
TASK=$(jq -r '.id // "none"' "$BODY" 2>/dev/null || echo none)
CRONJOB=$(field "$FULL_NS" cronjobs '{.items[0].metadata.name}' || true)
drain_job() {
  [[ -n $CRONJOB ]] && kubectl -n "$FULL_NS" create job e2e-drain --from="cronjob/$CRONJOB" >/dev/null &&
    kubectl -n "$FULL_NS" wait --for=condition=complete job/e2e-drain --timeout=180s >/dev/null
}
task_completed() {
  full GET "/v1/batch/tasks/$TASK"
  json '.status == "completed"'
}
check "batch: a Job of the CronJob asks the store to drain" drain_job
check "batch: the task is completed" poll 120 task_completed
check "batch: the result is there and holds no PII" json --arg dni "$DNI" '.result | tostring | contains("[PII:ES_DNI_") and (contains($dni) | not)'
check "batch: it ran on the off-peak backend, redacted" upstream local --arg dni "$DNI" 'map(select(.path == "/v1/chat/completions"))
  | length == 1 and (.[0].body | contains($dni) | not)'
http GET "http://127.0.0.1:$FULL_PORT/v1/batch/tasks/$TASK" "" --header "Authorization: Bearer $CLIENT_KEY" --header 'X-Tenant-Id: somebody-else'
check "batch: another tenant cannot read the task" status_is 404

log "hot reload"
pods "$FULL_NS" full-system >"$WORK/pods.before"
OLD_HASH=$(field "$FULL_NS" topologygateway/full-system '{.status.configHash}')
kubectl -n "$FULL_NS" patch factualcard refund-policy --type=merge -p '{"spec":{"content":"Refunds are paid within 7 days. Reference e2e-reloaded."}}' >/dev/null
hash_changed() {
  NEW_HASH=$(field "$FULL_NS" topologygateway/full-system '{.status.configHash}')
  [[ -n $NEW_HASH && $NEW_HASH != "$OLD_HASH" ]]
}
reloaded() {
  full POST /v1/chat/routing-preview "$(chat "$BILLING_TEXT")"
  header_is X-Topology-Config-Hash "$NEW_HASH"
}
same_pods() { pods "$FULL_NS" full-system | cmp -s - "$WORK/pods.before"; }
check "reload: the operator renders a new configuration" poll 60 hash_changed
check "reload: the running pods pick it up" poll 180 reloaded # the kubelet syncs ConfigMaps every 60 to 90 seconds
check "reload: no pod was replaced" same_pods
reset_mocks
full POST /v1/chat/completions "$(chat "$BILLING_TEXT")"
check "reload: requests carry the new card" upstream local 'map(select(.path == "/v1/chat/completions")) | length == 1 and (.[0].body | contains("e2e-reloaded"))'

log "failover"
kubectl -n "$MOCK_NS" scale deployment mock-local --replicas=0 >/dev/null
check "failover: the primary is down" kubectl -n "$MOCK_NS" wait --for=delete pod -l app=mock-local --timeout=90s
# The tier is explicit, so that a request that lands on the other backend did so because of the failover.
mock frontier DELETE /__log
full POST /v1/chat/completions "$(chat "$PLATFORM_TEXT" false topology-base)"
fallback_reported() { [[ $(header X-Topology-Fallback) == *local-llm* ]]; }
check "failover: chat still answers 200" status_is 200
check "failover: another backend took over" header_is X-Topology-Backend frontier-llm
check "failover: X-Topology-Fallback names the failed backend" fallback_reported
mock frontier DELETE /__log
full POST /v1/chat/completions "$(chat "$ART9_TEXT")"
refused() { [[ $STATUS == 451 || $STATUS == 502 || $STATUS == 503 || $STATUS == 504 ]]; }
check "failover: Art. 9 data fails closed" refused
check "failover: Art. 9 data never goes to a remote backend" upstream frontier 'length == 0'
kubectl -n "$MOCK_NS" scale deployment mock-local --replicas=1 >/dev/null
recovered() {
  full POST /v1/chat/completions "$(chat "$PLATFORM_TEXT" false topology-base)"
  status_is 200 && header_is X-Topology-Backend local-llm
}
check "failover: traffic returns to the primary" poll 150 recovered

# ---------------------------------------------------------------- sample 03: single sign-on, teams and budgets

log "sample 03: single sign-on, teams and budgets"
sed -e "s#https://anthropic.example.com/v1#$FRONTIER_URL#" -e "s#https://openai.example.com/v1#$LOCAL_URL#" \
  -e "s/replace-me-anthropic-token/$ANTHROPIC_TOKEN/" -e "s/replace-me-openai-token/$OPENAI_TOKEN/" \
  -e "s#issuerURL: .*#issuerURL: $ISSUER_URL#" -e "s#prometheusURL: .*#prometheusURL: $CORP_URL#" \
  -e 's/evaluationIntervalSeconds: .*/evaluationIntervalSeconds: 10/' \
  "$ROOT/config/samples/03-enterprise-sso-teams-budgets.yaml" >"$WORK/sso.yaml"
if grep -qE 'replace-me|example\.com/v1' "$WORK/sso.yaml"; then die "sample 03 has placeholders this script does not know"; fi
mock corp POST "/__spend?team=backend-team&usd=10"
kubectl -n "$SSO_NS" apply -f "$WORK/sso.yaml"
check "sso: gateway is Ready" gateway_ready "$SSO_NS" enterprise
SSO_PORT=$((PORT_BASE + 7)) SSO_ADMIN_PORT=$((PORT_BASE + 8))
read -r service port < <(endpoint "$SSO_NS" enterprise endpoint)
forward "$SSO_NS" "$service" "$SSO_PORT" "$port"
read -r service port < <(endpoint "$SSO_NS" enterprise adminEndpoint)
forward "$SSO_NS" "$service" "$SSO_ADMIN_PORT" "$port"
# token QUERY prints a JWT of the mock identity provider.
token() { mock corp GET "/__token?$1" && cat "$WORK/mock"; }
JWT=$(token 'sub=ana&groups=eng-backend') JWT_OTHER=$(token 'sub=bo&groups=sales') JWT_OLD=$(token 'sub=ana&groups=eng-backend&ttl=-3600')
sso() { http "$1" "http://127.0.0.1:$SSO_PORT$2" "${3:-}" --header "Authorization: Bearer ${4:-$JWT}"; }
messages() { chat "$1" "${2:-false}" "${3:-topology-xl}" | jq -c '.max_tokens = 1000'; }
responses() { jq -nc --arg text "$1" --argjson stream "${2:-false}" '{model: "auto", input: $text, $stream}'; }
# deltas FILTER joins what a filter finds in the events of the stream in $BODY.
deltas() { sed -n 's/^data: //p' "$BODY" | tr -d '\r' | jq -rj "$1"; }

http GET "http://127.0.0.1:$SSO_PORT/.well-known/topology-auth"
check "sso: the gateway says where to sign in" json --arg issuer "$ISSUER_URL" '.issuer == $issuer and .audience == "topology-gateway" and .endpoints.messages == "/v1/messages"'
reset_mocks
http POST "http://127.0.0.1:$SSO_PORT/v1/chat/completions" "$(chat hello)"
check "sso: a request without JWT gets 401" status_is 401
sso POST /v1/chat/completions "$(chat hello)" "$JWT_OLD"
check "sso: an expired JWT gets 401" status_is 401
sso POST /v1/chat/completions "$(chat hello)"
check "sso: a valid JWT gets 200" status_is 200
check "sso: X-Topology-Team" header_is X-Topology-Team backend-team
sso POST /v1/messages "$(messages hello)" "$JWT_OTHER"
check "sso: the default team may not use /v1/messages" status_is 403
check "sso: refused requests cause no call" upstream frontier 'length == 0'

reset_mocks
sso POST /v1/messages "$(messages "$PII_TEXT" true)"
check "messages: SSE answers 200 from the native backend" header_is X-Topology-Backend anthropic-frontier
restored() { [[ $(deltas "$1") == "$PII_TEXT" ]]; }
restored_input() { [[ $(deltas '.delta.partial_json? // empty' | jq -r .note) == "$PII_TEXT" ]]; }
check "messages: the client reads the original PII in the text" restored '.delta.text? // empty'
check "messages: and in the input of the tool" restored_input
check "messages: the stream ends with message_stop" grep -q '"type":"message_stop"' "$BODY"
check "messages: the upstream only saw markers and its own key" upstream frontier --arg dni "$DNI" --arg email "$EMAIL" --arg sha "$(sha "$ANTHROPIC_TOKEN")" \
  'length == 1 and .[0].path == "/v1/messages" and .[0].apiKeySHA256 == $sha and (.[0].authorizationSent | not)
    and (.[0].body | contains("[PII:ES_DNI_") and (contains($dni) or contains($email) | not))'

reset_mocks
sso POST /v1/responses "$(responses "$PII_TEXT" true)"
check "responses: SSE answers 200 from the OpenAI backend" header_is X-Topology-Backend openai-base
check "responses: the client reads the original PII" restored 'select(.type == "response.output_text.delta") | .delta'
check "responses: the stream ends with response.completed" grep -q '"type":"response.completed"' "$BODY"
check "responses: the upstream only saw markers" upstream local --arg dni "$DNI" --arg email "$EMAIL" \
  'length == 1 and (.[0].body | contains("[PII:ES_DNI_") and (contains($dni) or contains($email) | not))'

reset_mocks
sso POST /v1/messages "$(messages "$ART9_TEXT" true)"
check "messages: Art. 9 data is refused with 451" status_is 451
sso POST /v1/responses "$(responses "$ART9_TEXT" true)"
check "responses: Art. 9 data is refused with 451" status_is 451
no_calls_at_all() { upstream local 'length == 0' && upstream frontier 'length == 0'; }
check "agents: Art. 9 data caused no upstream call" no_calls_at_all

log "budgets"
state_is() { [[ $(field "$SSO_NS" teampolicy/backend-team '{.status.enforcementState}') == "$1" ]]; }
# budget_header STATE asks for the highest tier and looks at the state in the answer. A new annotation makes the kubelet update the
# mounted ConfigMap at once instead of within 90 seconds, which "reload" above has already waited for.
budget_header() {
  kubectl -n "$SSO_NS" annotate pods --all --overwrite "e2e=$RANDOM" >/dev/null
  sso POST /v1/messages "$(messages "What next?")"
  header_is X-Topology-Budget-State "$1"
}
pods "$SSO_NS" enterprise >"$WORK/pods.before"
same_sso_pods() { pods "$SSO_NS" enterprise | cmp -s - "$WORK/pods.before"; }
check "budget: 20 % is normal" poll 60 state_is normal
check "budget: the pods know it" poll 150 budget_header normal
mock corp POST "/__spend?team=backend-team&usd=42.5"
check "budget: 85 % is soft-degraded" poll 60 state_is soft-degraded
check "budget: the pods pick it up" poll 150 budget_header soft-degraded
check "budget: the highest tier is now base" header_is X-Topology-Effective-Max-Tier base
check "budget: and the base backend answers" header_is X-Topology-Backend openai-base
mock corp POST "/__spend?team=backend-team&usd=52.5"
check "budget: 105 % is hard-blocked" poll 60 state_is hard-blocked
check "budget: the pods refuse the team" poll 150 budget_header hard-blocked
check "budget: with 429" status_is 429
check "budget: and the code budget_exceeded" json '.type == "error" and .error.code == "budget_exceeded"'
sso POST /v1/chat/completions "$(chat hello)" "$JWT_OTHER"
check "budget: other teams go on" status_is 200
mock corp POST "/__spend?down=true"
check "budget: Prometheus is down, and the policy says so" poll 60 condition_is "$SSO_NS" teampolicy/backend-team BudgetEvaluated False
sso POST /v1/messages "$(messages hello)"
check "budget: the last decision stays (keep-last)" status_is 429
http GET "http://127.0.0.1:$SSO_ADMIN_PORT/api/v1/teams"
check "budget: the admin API shows the team" json '.items[] | select(.name == "backend-team") | .budget.state == "hard-blocked" and .budget.limitUSD == 50'
mock corp POST "/__spend?team=backend-team&usd=10"
check "budget: it recovers" poll 150 budget_header normal
check "budget: no pod was replaced" same_sso_pods

# ---------------------------------------------------------------- leaks

log "leaks"
printf '%s\n' "$TOKEN_OLD" "$TOKEN_NEW" "$FRONTIER_TOKEN" "$IMAGES_TOKEN" "$DECISIONS_TOKEN" "$CLIENT_KEY" "$ADMIN_KEY" \
  "$ANTHROPIC_TOKEN" "$OPENAI_TOKEN" "$JWT" "$JWT_OTHER" >"$WORK/tokens"
while read -r token; do printf '%s' "$token" | base64 -w0; echo; done <"$WORK/tokens" >"$WORK/tokens.b64"
cat "$WORK/tokens.b64" >>"$WORK/tokens"
printf '%s\n' "$DNI" "$IBAN" "$EMAIL" "$ART9_TEXT" >"$WORK/texts"
logs() {
  local ns pod
  for ns in "$SYSTEM_NS" "$QUICK_NS" "$FULL_NS" "$SSO_NS"; do
    for pod in $(kubectl -n "$ns" get pods -o name); do kubectl -n "$ns" logs "$pod" --all-containers --tail=-1 || return 1; done
  done
}
# clean PATTERNS COMMAND...: the output exists and holds none of the fixed strings. Matches are not printed.
clean() {
  local patterns=$1
  shift
  "$@" >"$WORK/dump" 2>/dev/null && [[ -s $WORK/dump ]] && ! grep -qFf "$patterns" "$WORK/dump"
}
RESOURCES=domains,factualcards,guardpolicies,inferencebackends,loraadapters,teampolicies,topologygateways
check "leaks: no token in a ConfigMap" clean "$WORK/tokens" kubectl get configmaps -A -o yaml
check "leaks: no token in a resource or its status" clean "$WORK/tokens" kubectl get "$RESOURCES" -A -o yaml
check "leaks: no token in a workload" clean "$WORK/tokens" kubectl get deployments,replicasets,pods,cronjobs,jobs -A -o yaml
check "leaks: no token in an event" clean "$WORK/tokens" kubectl get events -A -o yaml
check "leaks: no token in a log" clean "$WORK/tokens" logs
check "leaks: no PII and no prompt in a log" clean "$WORK/texts" logs
full_admin GET /api/v1/status
clean_body() { [[ -s $BODY ]] && ! grep -qFf "$WORK/tokens" "$BODY"; }
check "leaks: no token in the admin API" clean_body
# The controller must settle: no error left in the conditions after all of the above.
check "final: the quickstart is Ready" gateway_ready "$QUICK_NS" quickstart 60s
check "final: the full system is Ready" gateway_ready "$FULL_NS" full-system 60s
check "final: the enterprise gateway is Ready" gateway_ready "$SSO_NS" enterprise 60s

printf '\n%d passed, %d failed\n' "$PASSED" "$FAILED"
((FAILED == 0))
