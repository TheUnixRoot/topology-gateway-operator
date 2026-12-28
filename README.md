# Topology Gateway Operator

[![CI](https://github.com/TheUnixRoot/topology-gateway-operator/actions/workflows/ci.yml/badge.svg)](https://github.com/TheUnixRoot/topology-gateway-operator/actions/workflows/ci.yml)
[![License: MIT](https://img.shields.io/badge/License-MIT-blue.svg)](LICENSE)

**System 0 native LLM routing, guardrail and multimodal gateway operator for Kubernetes. Point it at a URL and a token
`Secret`, and go.**

You give it an OpenAI-compatible URL (vLLM, Ollama, NIM, OpenRouter, any hosted provider) and a `Secret` with its token. The
operator runs a stateless, highly available gateway in front of it that:

- **redacts personal data before anything leaves the pod**, and puts it back in the answer, also in the middle of a stream;
- **refuses GDPR Art. 9 data** (health, religion, politics...) with `451`, or keeps it on backends inside your trust boundary;
- **routes without asking a model**: domain, tier, facts and adapter are decided in process, by keywords and vectors;
- **injects self-describing facts** (`FactualCard`) and **LoRA adapters** where they apply;
- **exposes System 1 decisions, vision, image generation and batch work** behind the same guard;
- **serves coding agents**: Claude Code (`/v1/messages`) and Codex (`/v1/responses`) work with any chat backend, behind the same guard;
- **signs people in** with your identity provider, and gives each team its models and a **budget that degrades before it blocks**:
  no database, no Redis, no key per person;
- **fails over** between backends with a circuit breaker each, and caps loops and worst-case cost;
- **has no UI**: a headless admin API with OpenAPI 3.1, Prometheus metrics and a live event stream, ready for yours.

| Layer | What it does here | Who decides |
|---|---|---|
| **System 0** | privacy guard, routing, tier, cards, adapter | deterministic code, plus vectors from an embeddings backend when there is one. Never a language model |
| **System 1** | fast calibrated decisions, `POST /v1/systemone` | a small decision model |
| **System 2** | chat, vision, images | your large models |

## Architecture

```
  CONTROL PLANE                                                     you: kubectl / GitOps
 ┌───────────────────────────────────────────────────────────────────────────────────────┐
 │ InferenceBackend  LoRAAdapter  Domain  FactualCard  GuardPolicy  TeamPolicy           │  7 CRDs
 │ TopologyGateway                                                                       │
 └───────────────────────────────────────────┬───────────────────────────────────────────┘
                                             │ watch
                              ┌──────────────▼──────────────┐      Secrets are mounted by the kubelet.
   Prometheus ───────────────►│  topology-gateway-operator  │      The operator only checks and hashes them.
   what each team has spent   └──────────────┬──────────────┘
          ConfigMap gateway.yaml, no tokens  │  Deployment, Service, PDB, HPA, NetworkPolicy
  DATA PLANE                                 │
 ┌───────────────────────────────────────────▼───────────────────────────────────────────┐
 │  gateway pods: stateless, hot reload                                                  │
 │                                                                                       │
 │  :8080  JWT/key ─ team ─ Art. 9 ─ PII ─ loops, cost ─ System 0 router ─ breaker ─ SSE │──► chat, vision, images,
 │          401     429    451      ↑ redact             domain tier    failover     │   │    System 1, embeddings,
 │                                  └──────────────────── cards LoRA ──── rehydrate ─┘   │    provider batches
 │                                                                                       │
 │  :9090  headless admin API · OpenAPI 3.1 · SSE events · Prometheus · probes           │◄── your UI, Prometheus
 └───────────────────────────────────────────┬───────────────────────────────────────────┘
                                             │ redacted tasks only (optional)
                       ┌─────────────────────▼─────────────────────┐
                       │ batch-store: 1 replica, SQLite WAL on PVC │◄── CronJob batch-drain, in the off-peak window
                       └───────────────────────────────────────────┘
```

Both planes share one contract, `gateway.yaml` ([`internal/config`](internal/config/config.go)). Changes of domains, cards,
adapters, policies and backends are hot-reloaded without restarting a pod. A changed `Secret` or image rolls the pods.

## Quickstart

You need a cluster, `kubectl`, `helm` and an OpenAI-compatible endpoint.

```sh
git clone https://github.com/TheUnixRoot/topology-gateway-operator && cd topology-gateway-operator

# 1. The operator, from the release.
helm install topology --namespace topology-system --create-namespace \
  https://github.com/TheUnixRoot/topology-gateway-operator/releases/download/v0.2.0/topology-gateway-operator-0.2.0.tgz
```

To run your own build instead: `make docker-build`, load both images into the cluster (`kind load docker-image`) or push them to
your registry, and install `charts/topology-gateway-operator`.

2\. A URL and a token ([`config/samples/01-quickstart-url-token.yaml`](config/samples/01-quickstart-url-token.yaml)):

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: llm-token
stringData:
  token: replace-me
---
apiVersion: topology.theunixroot.dev/v1alpha1
kind: InferenceBackend
metadata:
  name: llm
spec:
  baseURL: https://llm.example.com/v1
  auth:
    tokenSecretRef: {name: llm-token, key: token}
  capabilities: [chat]
  models:
    chat: example-chat-model
---
apiVersion: topology.theunixroot.dev/v1alpha1
kind: TopologyGateway
metadata:
  name: quickstart
spec:
  backends:
    - name: llm
```

```sh
# 3. Use it like any OpenAI-compatible API.
kubectl apply -f config/samples/01-quickstart-url-token.yaml
kubectl wait --for=condition=Ready topologygateway/quickstart --timeout=120s
kubectl port-forward service/quickstart 8080:8080 9090:9090 &

curl -si localhost:8080/v1/chat/completions -H 'Content-Type: application/json' \
  -d '{"model": "topology-auto", "messages": [{"role": "user", "content": "Write to jane.doe@example.com about her order"}]}'
```

The provider receives `Write to [PII:EMAIL_1] about her order`. You read the address in the answer, and the decisions in the
headers.

## The full picture: System 0, System 1 and System 2

[`config/samples/02-full-system0-system1-system2.yaml`](config/samples/02-full-system0-system1-system2.yaml) deploys local and
hosted chat backends, embeddings, images, System 1, an adapter, two domains, two cards, an EU policy and the off-peak store.
The parts that make it more than a proxy:

```yaml
kind: Domain                          # where a request belongs
metadata: {name: customer-support}
spec:
  description: Customer questions about orders, invoices, payments, refunds, parcels and deliveries.
  keywords: [order, customer, invoice, refund]          # used without embeddings
  examples: [I was charged twice on my invoice]         # averaged into a centroid with embeddings
  preferredTier: base
  loraAdapterRef: support-tone
  subdomains:
    - {name: billing, keywords: [invoice, refund, charged]}
---
kind: LoRAAdapter                     # how it should sound
metadata: {name: support-tone}
spec: {backendRef: local-llm, adapterName: support-tone-v3, fallbackPolicy: base-model}
---
kind: FactualCard                     # what the model must know, and when
metadata: {name: refund-policy}
spec:
  scope: {domains: [customer-support], subdomains: [billing]}
  trigger: {mode: hybrid, keywords: [refund], examples: [How long does a refund take], minScore: 0.72}
  placement: {slot: system-suffix, priority: 50, maxTokenBudget: 300}
  content: Refunds are paid to the original payment method within 14 days after the return is received.
```

Ask the router what it would do. No language model is called:

```sh
curl -s localhost:8080/v1/chat/routing-preview -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"messages": [{"role": "user", "content": "I was charged twice and want a refund"}]}' |
  jq '{domain, subdomain, tier, tierReason, backend, lora, cards: [.cards[].name], routingMode, estimatedCostUSD}'
```

System 1 answers typed questions with calibrated numbers. `type` is `choice`, `score`, `noul` (yes or no) or `box`:

```sh
curl -s localhost:8080/v1/systemone -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' -d '{
  "state": "The parcel arrived broken and the customer is angry",
  "questions": {
    "urgent": {"type": "noul", "instructions": "Does the customer need an answer today?"},
    "team":   {"type": "choice", "instructions": "Which team handles it?", "criteria": {"billing": "Money", "shipping": "Parcels"}}
  }}'
# {"answers": {"urgent": {"type": "noul", "noul": 0.94}, "team": {"type": "choice", "choice": "shipping", ...}}}
```

Work that can wait goes to the off-peak queue, and runs when the window of its backend opens:

```sh
curl -s localhost:8080/v1/batch/tasks -H "Authorization: Bearer $KEY" -H 'Content-Type: application/json' \
  -d '{"endpoint": "chat", "body": {"messages": [{"role": "user", "content": "Summarise the incident report"}]}}'
curl -s localhost:8080/v1/batch/tasks/$ID -H "Authorization: Bearer $KEY"
```

## Coding agents, single sign-on and budgets

[`config/samples/03-enterprise-sso-teams-budgets.yaml`](config/samples/03-enterprise-sso-teams-budgets.yaml) lets people use the
gateway with the tokens of your identity provider (Keycloak, Entra ID, Okta, any OIDC issuer). The pods verify signatures in memory.

```yaml
kind: TopologyGateway
spec:
  gatewayAuth:
    enabled: true
    oidc: {enabled: true, issuerURL: https://idp.example.com/realms/corp, audience: topology-gateway}
  budgets: {enabled: true, prometheusURL: http://prometheus-operated.monitoring.svc:9090}
---
kind: TeamPolicy
metadata: {name: backend-team}
spec:
  match: {oidcGroups: [eng-backend]}
  access: {maxTier: xl, allowedEndpoints: [chat, responses, messages]}
  budget: {enabled: true, window: 24h, limitUSD: 50, softThresholdPct: 80, softAction: downgrade-to-tier, softMaxTier: base}
```

At 80 % of its budget the team goes on with smaller models, and at 100 % it gets `429 budget_exceeded`. The operator reads the spending
in Prometheus; the pods take the decision over without a restart.

Developers need one [command-line tool](docs/cli.md) and no API key:

```sh
topology login --gateway https://gateway.example.com     # browser with PKCE, or --device-flow over SSH
topology configure claude-code --write                   # or codex, opencode, copilot-byok, cline
```

`configure` prints the settings; `--write` merges them into the file of the agent and keeps a backup. Claude Code, Codex and Copilot CLI
then ask `topology token` for a fresh token by themselves. The [guide](docs/enterprise.md) has the details, the limits of budgets and
the upgrade from v0.1.

Already running LiteLLM? [Put one in front of the other](docs/litellm-coexistence.md).

## The privacy pipeline

Every endpoint runs the same steps in the same order. A step that refuses ends the request; nothing has left the pod by then.

| Step | | Refusal |
|---|---|---|
| Auth | bearer key when `gatewayAuth.enabled`, token of the identity provider with `gatewayAuth.oidc` | `401` |
| Team | endpoints, domains, tier and budget of the `TeamPolicy` | `403` `429` |
| Parse | JSON up to 32 MiB and 1,000,000 values. Compressed and multipart bodies cannot be inspected and are refused | `400` `413` `415` |
| 1 | **GDPR Art. 9** detector: an embedded English and Spanish lexicon, configurable | `451 gdpr_art9_blocked` |
| 2 | **PII** becomes `[PII:TYPE_N]`: Spanish DNI/NIE, IBAN, cards, e-mail, phone, IPv4, Chinese resident ID and phone, and **credentials**: the keys of more than 60 services, private keys, and passwords and tokens named in the text (`DB_PASSWORD=...`, "the password is ..."). Checksums are verified. Text behind JSON escapes or URL encoding is read too, and so are text files sent as base64 (UTF-8, Latin-1 and UTF-16) | |
| 3 | **Loops and cost**: repeated tool calls, identical requests, worst-case price | `429` |
| 4 | **System 0**: domain, tier, cards and adapter, on redacted text only | |
| 5 | **Upstream** with a circuit breaker per backend and failover | `502` `503` `504` |
| 6 | **Rehydration** of JSON, SSE and tool-call arguments, also when a marker is split between events | |
| 7 | **Telemetry**: metrics and events, without any text of the request | |

- The original text only ever reaches a backend with `local: true`, and only with `pii.skipForLocalBackends: true`. With
  `pii.redact: false` nothing is redacted.
- With `art9.allowOnLocalBackends: true`, special-category requests are served by `local: true` backends only. When none is
  available the answer is `451`, never a remote backend. Embeddings follow the same rule.
- `failMode: audit` records violations instead of refusing them. It does not turn redaction off.
- The map that undoes the redaction lives in memory for one request. Off-peak tasks are stored redacted, so their results keep
  the markers.
- Caches, sessions, loop counters, tasks and provider batches belong to a tenant: the API key, or with single sign-on the
  user (`sub`), together with `X-Tenant-Id` when `gatewayAuth` is on, so nobody reads the tasks of another caller by naming its
  tenant. Without `gatewayAuth` the header is all there is, and it is not verified. Only a digest is kept. A client that changes its
  API key no longer sees its earlier tasks; a new token of the same user changes nothing.
- The credential of a backend never reaches a client: an error, or any other answer or stream event that quotes it, is replaced
  or refused. Only dummies shorter than 16 characters (`none`, `EMPTY`) may appear inside a normal answer.

**What it does not do.** The detectors are lexical and read text. They do not look into images, audio, PDFs or files uploaded straight to a
provider with `input_file_id` of `/v1/batches`. Such requests say `X-Topology-Guard-Action: ALLOW_UNINSPECTED`, or `REDACT` when something
else in them was redacted. A password with blanks, a key named only after its service (`dropbox: ...`), or a bare token without a known
format is not recognised. Credentials in the URL of an image or a file and in the `headers` and `authorization` of an `mcp` tool are left as
they are, because the provider needs them. Only `sk-`, GitHub and AWS keys and JWTs are redacted there too, as in `v0.2.0`. A base64 file
quoted inside a longer text is not decoded. The detectors can miss personal data in unusual spellings, and loop counters live in each
replica. Special-category data counts when the text is about somebody: "my son", "she has", an e-mail address or an id, or one of about 400
common given names in front of a verb ("Marta tiene ..."). A name that the list does not know is no such context, nor is one without its
capital letter, so "Nerys has diabetes" passes. Racial or ethnic origin has no category of its own; `art9.extraRules` can add terms for it
under one of the six. Some 270 whole phrases with a technical meaning are let through, such as `framework-agnostic`, `converting to int` or
`sha256 fingerprint` (`technical` in [rules.json](internal/guard/rules.json)). Every other use of such a word is judged as if it were about
a person, so "the fingerprint of the certificate" is refused in a text with an e-mail address. Treat the gateway as a strong layer, not as
the whole of your GDPR compliance.

## HTTP API

| Data plane, `:8080` | |
|---|---|
| `POST /v1/chat/completions` | JSON and SSE, text and images. `X-Dry-Run: true` previews, `X-Execution-Mode: offpeak` queues |
| `POST /v1/responses` | OpenAI Responses API, for Codex. JSON and SSE |
| `POST /v1/messages`, `/v1/messages/count_tokens` | Anthropic Messages API, for Claude Code. JSON and SSE |
| `GET /.well-known/topology-auth` | issuer, audience and endpoints, for the `topology` command. Public, no secrets |
| `POST /v1/chat/routing-preview` | the full decision, without calling a model |
| `POST /v1/systemone`, `POST /v1/decisions` | System 1 |
| `POST /v1/images/generations` | image generation |
| `POST` `GET /v1/batches`, `GET /v1/batches/{id}`, `POST /v1/batches/{id}/cancel` | the batch API of a provider |
| `POST` `GET /v1/batch/tasks`, `GET` `DELETE /v1/batch/tasks/{id}` | the off-peak queue |
| `GET /v1/models` | virtual models: `topology-auto`, `topology-s`, `-base`, `-xl`, `-xxl` |

`model` can be a virtual model, the id of a model you configured (preferred, with failover) or anything else, which means
automatic. Clients that hardcode a model name keep working.

| Request header | |
|---|---|
| `X-Tenant-Id` | separates tenants that share an API key: caches, sessions, loop counters, tasks and batches |
| `X-Session-Id` | conversation, else derived from its first messages |
| `X-Upstream-Authorization` | credential for `auth.mode: passthrough` backends when the gateway has keys of its own. It goes to one provider only |

| Response header | |
|---|---|
| `X-Topology-Domain`, `-Subdomain` | where the request was routed |
| `X-Topology-Tier` | the tier chosen for the request |
| `X-Topology-Backend` | the backend that answered |
| `X-Topology-LoRA`, `-Cards` | what was applied |
| `X-Topology-Fallback` | what failed before, as `backend=reason` |
| `X-Topology-Routing-Mode` | `semantic` or `lexical` |
| `X-Topology-PII-Redacted` | `true` or `false` |
| `X-Topology-Guard-Action` | `ALLOW`, `REDACT`, `BLOCK_ART9`, `BLOCK_LOOP`, `BLOCK_COST`, `ART9_LOCAL_ONLY`, `ALLOW_UNINSPECTED`, `AUDIT_*` |
| `X-Topology-Team`, `-Budget-State`, `-Effective-Max-Tier` | the policy of the caller, the state of its budget and the tier limit it leaves |
| `X-Topology-Config-Hash` | equals `status.configHash` once the pod has reloaded |

## Headless admin API

The gateway ships no HTML. Port `:9090` has what a UI needs, described by [`docs/openapi.yaml`](docs/openapi.yaml) and served
by every pod at `/api/v1/openapi.json`:

| `:9090` | |
|---|---|
| `GET /api/v1/status` | version, configuration, routing mode, what is degraded |
| `GET /api/v1/backends` | live circuit breakers and counters |
| `GET /api/v1/domains`, `/cards`, `/loras` | the catalogue, centroids, activations and fallbacks |
| `GET /api/v1/guard` | the effective policy and its counters |
| `GET /api/v1/teams` | the teams, their limits and the state of their budgets |
| `GET /api/v1/batch/stats` | the off-peak queue |
| `GET /api/v1/events/stream` | live events (SSE) with `Last-Event-ID` and heartbeats |
| `POST /api/v1/reload` | reload now |
| `GET /metrics` `/healthz` `/readyz` | Prometheus and probes, always open |

```js
const res = await fetch(`${admin}/api/v1/events/stream`, { headers: { Authorization: `Bearer ${key}` } });
// event: request
// data: {"type":"request","domain":"customer-support","tier":"base","backend":"local-llm","status":200,"latencyMs":412,...}
```

- `adminAPI.authSecretRef` protects `/api/v1/*` with a bearer key. `EventSource` cannot send headers, so use `fetch`.
- `adminAPI.corsOrigins` lists the origins of your UI. The default is none.
- Counters and events belong to one replica. Aggregate with Prometheus, or read every pod.
- No route returns a prompt, personal data or a token, with one exception: `metrics.includeUserLabel: true` puts the names of the users
  on `/metrics`, which needs no key.

## Custom resources

All are namespaced and refer to objects of their own namespace. `kubectl explain topologygateway.spec` documents every field.

| Kind | Main fields | Defaults worth knowing |
|---|---|---|
| **InferenceBackend** | `baseURL`, `protocol` (`openai`, `anthropic`), `auth.{mode, tokenSecretRef}`, `local`, `tier`, `capabilities`, `models`, `decision`, `diffusion`, `batch`, `pricing`, `timeoutSeconds`, `circuitBreaker` | `mode: secret`, `tier: base`, 60 s, circuit opens after 3 failures for 30 s |
| **LoRAAdapter** | `backendRef`, `adapterName`, `injectionMode` (`header`, `model-name`), `headerName`, `version`, `fallbackPolicy` (`base-model`, `fail`) | `X-LoRA-Adapter`, `base-model` |
| **Domain** | `description`, `keywords`, `examples`, `preferredTier`, `loraAdapterRef`, `systemPrompt`, `subdomains` | |
| **FactualCard** | `scope.{domains, subdomains, tiers, executionModes}`, `trigger.{mode, keywords, examples, minScore}`, `placement.{slot, priority, maxTokenBudget}`, `content` | `always`, `system-suffix`, 350 tokens, `minScore: 0.72` |
| **GuardPolicy** | `failMode`, `pii`, `art9.{block, threshold, allowOnLocalBackends, disabledCategories, extraRules}`, `finops.maxReqCostUSD`, `loopGuard` | fail closed, redact, block from 0.7, 1 USD, 5 repeats of a tool call, 5 equal requests in 60 s |
| **TeamPolicy** | `priority`, `match.{oidcGroups, oidcSubjects, default}`, `access.{maxTier, allowedDomains, allowedEndpoints, maxReqCostUSD}`, `budget.{window, limitUSD, softThresholdPct, softAction, softMaxTier, hardThresholdPct, hardAction}` | priority 100; 24 h, soft at 80 % to tier `base`, hard at 100 % with `429` |
| **TopologyGateway** | `replicas`, `image`, `backends[].{name, priority}`, `policyRef`, selectors, `routing`, `endpoints`, `gatewayAuth`, `teamPolicySelector`, `budgets`, `adminAPI`, `service`, `autoscaling`, `pdb`, `networkPolicy`, `metrics` | 2 replicas, `routing.mode: auto`, everything on but batch; without `policyRef` the fail-closed defaults apply |

Semantics that matter:

- **Tiers** are `s` < `base` < `xl` < `xxl`. The selector scores each request (length, reasoning, code, tools, history) and never
  goes under `preferredTier`. A domain with an adapter uses the tier of the backend that serves it, unless the client names a tier.
- **Failover** prefers the same tier, then higher tiers, then lower ones; inside a tier, the lowest `priority`.
- **Cards** in `system-prefix` come first and do not depend on the client prompt, which keeps the prompt caches of the backends
  warm. Cards share `routing.maxCardTokensPerRequest`; one that does not fit is left out whole.
- **Selectors**: an omitted `domainSelector` or `factualCardSelector` selects every object of the namespace. Adapters come from
  the selected domains; `loraSelector` adds others.
- **Passthrough** is for one provider per gateway. The credential of the client only goes to the scheme and host of the first
  passthrough backend by priority; those elsewhere are never called and show in the status as `PassthroughOrigin`. Stored tasks
  never use passthrough backends, because the credential of a client is not stored.
- **Circuit breakers** open on 5xx, 429, timeouts and errors that arrive inside a stream or a 200. An error that blames the
  request does not count. Attempts that fail also count for `loopGuard.maxIdenticalRequests`, so raise it together with
  `circuitBreaker.failureThreshold`. Embedding calls have a circuit of their own: when
  they fail, routing falls back to keywords and the chat goes on.
- **Off-peak tasks** wait for the window of a backend that can run them, for a free slot and for a circuit to close. Waiting costs
  no attempt. The store starts by itself within a minute after a window opens; the CronJob is one more trigger, so its schedule
  need not match every window. Turning `endpoints.batch.offpeak` off deletes the volume and every stored task.
- **Memory**: each pod spends up to 256 MiB on the requests it holds, and as much on the work on them, then answers
  `503 gateway_busy` with `Retry-After`. A body takes about twice its size until it is answered, so that is at most 128 MiB of
  bodies at once. Give the pods 1.5 GiB or more when you expect bodies of many megabytes.
- **Broken references degrade, they do not break.** A missing backend, adapter or `Secret` is left out of the configuration and
  reported in the conditions (`BackendsSynced`, `Degraded`) and as an event. A policy that disappears or becomes
  invalid is never replaced by a looser one: the pods get the stricter of the last good policy and the fail-closed defaults. An
  operator that restarts in that state reads the last good policy from the ConfigMap `<gateway>-config`, so leave that one alone.
- **Names that are taken**: the operator never touches or uses an object that does not belong to the gateway, and reports
  `NameConflict`. With a foreign `<gateway>-batch-store` Service no task and no key is sent. With a foreign `<gateway>-config`
  ConfigMap the operator removes the pods of the gateway, because they would send your tokens wherever that file says.

`kubectl get topology` lists all of them. The gateways of the first two samples:

```
$ kubectl get topologygateways -A
NAMESPACE     NAME          READY   REPLICAS   DESIRED   BACKENDS   DOMAINS   CARDS   ROUTING    AGE
full-system   full-system   True    2          2         5          2         2       semantic   2m3s
quickstart    quickstart    True    2          2         1                            lexical    2m14s
```

## Operating it

- **Install** with the [chart](charts/topology-gateway-operator). `watchNamespaces` replaces the `ClusterRole` by one `Role` per
  namespace. `webhook.enabled` refuses invalid specs at apply time and needs cert-manager or your own certificate.
  References to missing objects always show in the status, because objects may arrive in any order.
- **Rotate** a token by changing its `Secret`: the pods roll. `gatewayAuth` accepts several keys, one per line.
  Provider batches belong to a client by the names of the gateway, its namespace and the backend, so renaming one hides them.
- **Budgets** need a Prometheus that scrapes the pods. `metrics.prometheusRule.enabled` of the chart adds a recording rule and alerts
  for budgets and sign-in.
- **Metrics** of the data plane start with `topology_gateway_`, those of the operator with `topology_operator_`.
- **Pods** run as non-root with a read-only root filesystem, no capabilities and the `RuntimeDefault` seccomp profile. They pass
  the `restricted` Pod Security level.

## Security Model & Troubleshooting

- **Tokens** stay in their `Secret`. The kubelet mounts them into the pods; the operator only checks and hashes them. They never
  appear in a ConfigMap, status, event, log, metric or answer of the admin API.
- **The ConfigMap `<gateway>-config` decides where tokens go**: it holds the URLs of the backends. The operator therefore only lets
  pods run with a ConfigMap that belongs to the gateway by its owner reference, and never overwrites one that does not.
- **What is refused is explained** in the conditions and events: `kubectl describe topologygateway <gateway> -n <ns>`.

**The pods are gone and `Degraded` says `NameConflict`.** `<gateway>-config` lost its `OwnerReference`, for example in a restore or
a manual edit, or somebody else created it. For security the operator removed the pods of the gateway and of the batch store. Stored
tasks are kept. Look at the ConfigMap, make sure that nobody else needs it, and delete it:

```sh
kubectl delete configmap <gateway>-config -n <ns>
```

The operator writes a new one and starts the pods within a minute. The message in the condition has the command with your names.

## Development

```sh
make build         # bin/gateway, bin/operator and bin/topology
make test          # unit tests and the envtest suite, with the race detector
make verify        # format, vet, drift of generated files, leak scan, chart, tests
make docker-build  # both images
make e2e           # everything in an ephemeral kind cluster
make cli-dist      # the topology command for Linux, macOS and Windows
make bench         # the benchmark on this machine, see bench/README.md
```

[`scripts/smoke-real-upstream.sh`](scripts/smoke-real-upstream.sh) streams a synthetic identity number through a local gateway to a
real provider. It reads `UPSTREAM_URL`, `UPSTREAM_MODEL` and `UPSTREAM_API_KEY` from the environment and never stores or prints them.
A tag `v*` publishes the images for amd64 and arm64, the chart and the `topology` command. See the [changelog](CHANGELOG.md).

| Path | |
|---|---|
| `api/v1alpha1` | the seven types |
| `cmd/gateway`, `cmd/operator` | the two binaries. `gateway` also has `batch-store`, `batch-drain` and `healthcheck` |
| `internal/guard`, `router`, `vsr`, `cards` | System 0 |
| `internal/upstream`, `batch`, `telemetry`, `gateway` | the data plane |
| `cmd/topology`, `internal/cli` | the command for developers |
| `internal/auth`, `protocol` | single sign-on; the APIs of coding agents |
| `internal/controller`, `budget`, `webhook`, `validation` | the control plane |
| `internal/config` | the contract between both |
| `bench` | open-loop load generator, mock upstream and the comparison with LiteLLM |

### Verified results

Measured for `v0.2.0` on 2026-12-27 on one Linux amd64 machine with 4 shared cores: Go 1.27.5, envtest 1.38.0, kind v0.33.0 with Kubernetes
1.34.0. `make verify`, `make e2e` and `make bench` repeat them.

| Check | Result |
|---|---|
| `go test -race ./...` with envtest | 726 tests, 1,832 with subtests, in 33 packages: 0 failed, 0 skipped |
| Statement coverage of `cmd` and `internal` | 94.8 % when each package only counts its own tests |
| `scripts/e2e-kind.sh`: both images, the chart, single sign-on, teams, budgets and the agent APIs on a real cluster | 108 checks passed, 0 failed, 3 min 52 s |
| `gofmt`, `go vet`, drift of generated files, private identifiers, `helm lint` | clean |
| Image size | gateway 29.5 MB, operator 52.1 MB |
| Time added by the whole pipeline at 100 requests per second | median 0.7 to 1.0 ms; at p99 0.6 to 6.4 ms, and 15.9 ms with streams of `/v1/messages` |
| Requests of the benchmark with personal values that reached the upstream raw | 0 of 8,070 through the gateway, all 8,070 without it |
| Turns with Art. 9 data that reached the upstream | 0 of 25. The first run missed 2, and the detector was extended for them |

[bench/RESULTS_LOCAL.md](bench/RESULTS_LOCAL.md) has all figures of the benchmark, and [bench/README.md](bench/README.md) its method and
limits. LiteLLM was not measured: its image could not be downloaded there. `bench/run-vs-litellm.sh` compares both on your machine.

The providers, the identity provider and Prometheus of these tests are mocks. Codex, Claude Code and the Python SDKs of OpenAI and
Anthropic were run against mock providers. CI runs the tests of the `topology` command on macOS and Windows too. Not tested: live
providers, a real identity provider or Prometheus server, cert-manager, a real autoscaler, the arm64 images, and a real sign-in or a
coding agent on macOS and Windows.

## Acknowledgements

The detection of credentials builds on the work of others, and is better for it:

- [**privacy-filter**](https://github.com/packyme/privacy-filter) by [PackyMe](https://www.packyapi.com), a filter for personal data and
  secrets in front of LLMs. The idea of reading a password from the words before it, the lists of what is *not* a secret, the support for
  Chinese, and 20 of our test cases come from there. If you want such a filter as a Go package or a small HTTP or gRPC service, without
  Kubernetes, use theirs.
- [**gitleaks**](https://github.com/gitleaks/gitleaks) and its contributors, who collected the formats of the keys that both projects use.

Both are MIT licensed. We rewrote their rules for our scanner, so mistakes in them are ours. Neither project is affiliated with this one.
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md) has the details and the licenses.

## License

[MIT](LICENSE)
