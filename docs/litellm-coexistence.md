# Running next to LiteLLM

LiteLLM and the Topology Gateway solve different problems. LiteLLM is a hub: connectors for many providers, virtual keys, teams and
spend records in a database. The Topology Gateway is a guard and a router: it keeps no state, removes personal data before anything
leaves the pod, and chooses the tier of every request in process. Many teams want both. There are two ways to chain them, and the
order decides **who sees the raw text**.

| | A. LiteLLM in front | B. Topology Gateway in front |
|---|---|---|
| Clients keep their LiteLLM keys and URL | yes | no: they get a new URL, and OIDC tokens or a gateway key |
| Who sees raw personal data | LiteLLM, its logs, callbacks and caches; the gateway | the gateway only |
| Providers reachable | those with an OpenAI or Anthropic API | all the connectors of LiteLLM |
| Spend per user | LiteLLM, per virtual key | the gateway, per `TeamPolicy`; LiteLLM only sees one key |
| Tier and model chosen by | the gateway | the gateway, among the model names that LiteLLM offers |
| Best for | an installation of LiteLLM whose clients cannot change | new clients, and whenever raw data must not reach a database |

LiteLLM reads its options from its own `config.yaml`. The options below were checked against version 1.115.1, with the requests listed
under [What was tested](#what-was-tested).

## A. LiteLLM in front, for the keys that already exist

```
client ── LiteLLM key ──► LiteLLM ── one gateway key ──► Topology Gateway ──► provider
            raw text ─────────┘                              └── redacted text ──►
```

LiteLLM, `config.yaml`:

```yaml
model_list:
  - model_name: topology-auto
    litellm_params:
      model: openai/topology-auto                 # the gateway chooses the real model
      api_base: http://private-llm.llm.svc:8080/v1
      api_key: os.environ/TOPOLOGY_GATEWAY_KEY
litellm_settings:
  num_retries: 0                                  # the gateway already fails over between backends
  turn_off_message_logging: true                  # callbacks would get the raw text
general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY
  forward_client_headers_to_llm_api: true         # X-Session-Id and X-Tenant-Id, see below
router_settings:
  num_retries: 0
  disable_cooldowns: true                         # a refusal by policy is no failure of the backend
```

The gateway:

```yaml
apiVersion: topology.theunixroot.dev/v1alpha1
kind: TopologyGateway
metadata: {name: private-llm, namespace: llm}
spec:
  backends:
    - name: provider                              # an InferenceBackend, as in the quickstart
  gatewayAuth:
    enabled: true
    apiKeySecretRef: {name: gateway-keys, key: keys}   # one key per line; LiteLLM has one of them
  networkPolicy: {enabled: true}
```

What you give up:

- **LiteLLM sees everything raw.** `turn_off_message_logging` covers its callbacks. Response caching, the option
  `store_prompts_in_spend_logs` and any guardrail of LiteLLM that calls a service work on the raw text as well: leave them off, or treat
  LiteLLM and its database as systems that process personal data.
- **The gateway sees one client.** Its `TeamPolicy` budgets apply to LiteLLM as a whole, so per-user limits belong to LiteLLM.
- **Conversations need an id.** The loop guard counts equal requests of one tenant and conversation. With one shared key, six users who say
  "thanks" within a minute look like one client in a loop, and the sixth gets `429`. Let the clients send `X-Session-Id` or
  `X-Tenant-Id` and forward the headers as above, or raise `loopGuard.maxIdenticalRequests` in the `GuardPolicy`. Forwarding is
  meant for every `x-` header of the client, so check what yours send. Version 1.115.1 did not pass on `x-api-key`.
- **Two accounts of the same spend.** LiteLLM has no price for `topology-auto`, because the gateway picks the model afterwards. The cost that
  it records is zero, or an average if you set `input_cost_per_token` and `output_cost_per_token`. The real cost per tier is in
  `topology_gateway_cost_usd_total`.
- **Refusals change their shape.** The status stays (`451`, `429`), but LiteLLM writes its own envelope: `code` holds the status as a text, and
  the code of the gateway, such as `gdpr_art9_blocked`, moves to `provider_specific_fields.code`. The `X-Topology-*` headers arrive as
  `llm_provider-x-topology-*`.

## B. Topology Gateway in front, LiteLLM as the connector hub

```
client ── OIDC token ──► Topology Gateway ── one LiteLLM key ──► LiteLLM ──► any provider
           raw text ─────────┘                 └── redacted text ──►
```

LiteLLM keeps the model list and the provider keys:

```yaml
model_list:
  - model_name: small
    litellm_params: {model: bedrock/example.small-model, aws_region_name: eu-central-1}
  - model_name: frontier
    litellm_params: {model: vertex_ai/example-frontier-model, vertex_location: europe-west1}
litellm_settings:
  num_retries: 0                                  # one place decides about retries: the gateway
general_settings:
  master_key: os.environ/LITELLM_MASTER_KEY
```

One `InferenceBackend` for each tier, both with the URL of LiteLLM:

```yaml
apiVersion: topology.theunixroot.dev/v1alpha1
kind: InferenceBackend
metadata: {name: hub-small, namespace: llm}
spec:
  baseURL: http://litellm.llm.svc:4000/v1
  auth: {tokenSecretRef: {name: litellm-key, key: token}}   # a virtual key of LiteLLM
  tier: s
  capabilities: [chat, responses, messages]                 # /v1/messages goes to LiteLLM as chat completions
  models: {chat: small}                                     # a model_name of LiteLLM
  pricing: {inputPer1M: 0.1, outputPer1M: 0.4}              # your prices: budgets and metrics use them
---
apiVersion: topology.theunixroot.dev/v1alpha1
kind: InferenceBackend
metadata: {name: hub-frontier, namespace: llm}
spec:
  baseURL: http://litellm.llm.svc:4000/v1
  auth: {tokenSecretRef: {name: litellm-key, key: token}}
  tier: xxl
  capabilities: [chat, responses, messages]
  models: {chat: frontier}
  pricing: {inputPer1M: 5, outputPer1M: 25}
---
apiVersion: topology.theunixroot.dev/v1alpha1
kind: TopologyGateway
metadata: {name: private-llm, namespace: llm}
spec:
  backends: [{name: hub-small, priority: 1}, {name: hub-frontier, priority: 2}]
```

What you give up:

- **Never set `local: true` on these backends.** LiteLLM may run in your cluster, but it sends the text on to a provider. A local backend may
  be allowed to receive special-category data and to skip the redaction.
- **LiteLLM no longer knows your users.** Its spend records show the key of the gateway. Use one virtual key per backend to see the split by
  tier there, and `TeamPolicy` with its metrics for people and teams.
- **Prices live twice.** The gateway computes costs from `pricing` of the backend. Keep it in line with what LiteLLM charges.
- **One hop more is one more thing to fail.** All tiers share one LiteLLM: run several replicas of it, because a failover from `hub-small` to
  `hub-frontier` ends at the same place. A backend that talks to a provider directly, with a higher `priority` number, is a real plan B.
- **Do not hide models behind fallbacks of LiteLLM.** If `small` falls back to an expensive model inside LiteLLM, the tier header, the budgets
  and the cost metrics of the gateway are wrong.
- **Reversible, not anonymous.** The markers that LiteLLM stores (`[PII:...]`) only have a meaning inside the one request, in the memory of the
  gateway. Text that the detectors do not recognise passes as it is.

## Retries, timeouts and streams, in both orders

- Retry in one place. With retries on both sides, one failing provider gets the product of both numbers. The gateway tries the next backend
  before the first byte of an answer and never repeats a stream that has begun.
- Set the timeout of the outer proxy above that of the inner one, or the outer one gives up while the inner one still pays for tokens.
- Both pass streams through event by event. An ingress in front of either must not buffer `text/event-stream`.
- Do not put the same policy in both. Two guardrails, two caches or two budgets disagree sooner or later, and the client sees whichever
  answers first.

## What was tested

Both chains ran with the configurations above, LiteLLM 1.115.1 as the Python package, the gateway of this repository and the mock upstream of
the [benchmark](../bench/README.md) instead of a provider, on one machine without Kubernetes:

- **A:** chat as JSON and as a stream, `/v1/responses` and `/v1/messages` with a card number: the number came back in every answer and never
  reached the upstream. A message with health data got `451`. Seven equal messages passed with an `X-Session-Id` each; without ids, the sixth
  got `429`.
- **B:** the same calls, answered with the original number while LiteLLM and the upstream only had the marker. A trivial question went to
  `small`, a hard one to `frontier`.

Not tested: LiteLLM with its database, virtual keys and callbacks, the connectors of real providers, and the official container image.

For the cost of each hop in milliseconds, measure on your own hardware with [`bench/run-vs-litellm.sh`](../bench/run-vs-litellm.sh). This
page gives no figures on purpose.
