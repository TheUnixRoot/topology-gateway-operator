# Single sign-on, teams and budgets

People and their coding agents use the gateway with the tokens of your identity provider. A `TeamPolicy` says what each group may use
and spend. There is no user database, no Redis and no `Secret` per person: the pods verify signatures in memory, and the spending is
what Prometheus already knows.

[`config/samples/03-enterprise-sso-teams-budgets.yaml`](../config/samples/03-enterprise-sso-teams-budgets.yaml) has everything on
this page in one file.

## 1. The gateway trusts your identity provider

```yaml
kind: TopologyGateway
spec:
  gatewayAuth:
    enabled: true                                      # oidc works without it, but v0.1 would then open the gateway
    oidc:
      enabled: true
      issuerURL: https://idp.example.com/realms/corp   # equal to the "iss" claim, character by character
      audience: topology-gateway                       # must be in the "aud" claim
      groupsClaim: groups                              # a path such as realm_access.roles works too
```

| Field | Default | |
|---|---|---|
| `jwksURL` | from the discovery document | set it when the pods reach the keys at another address |
| `allowedAlgorithms` | `RS256`, `ES256`, `EdDSA` | `none` and HMAC do not exist here |
| `usernameClaim` | `email`, else `sub` | only a name for people: rights never depend on it |
| `jwksRefreshSeconds` | 300 | an unknown key id also refreshes, at most once in 10 seconds |
| `clockSkewSeconds` | 30 | |
| `allowAPIKeyFallback` | `false` | also accept the keys of `gatewayAuth.apiKeySecretRef`, for services without a user |

- The token arrives as `Authorization: Bearer`, or as `x-api-key` on `/v1/messages` and `/v1/models`, where Anthropic clients put it. It
  is never sent to a backend.
- When the provider is away, tokens signed with a known key keep working. A pod that never got the keys answers `503`.
- A user who leaves keeps access until the token expires: verification is stateless. Use short lifetimes.
- Keycloak writes groups with their path: `/eng-platform`. Match that text, or turn "Full group path" off in the mapper.
- Entra ID leaves the groups out of the token of a user who has too many. Such a token cannot show that its owner is *not* in a
  restricted team, so it gets `403 team_required` wherever a policy with `oidcGroups` could apply. In the token configuration of the
  application, choose "Groups assigned to the application". A groups claim that is neither a text nor a list of texts, such as a list
  of objects, counts as unknown in the same way.
- With `networkPolicy.allowExternalEgress: false` the pods cannot reach a provider outside the cluster. The status says so.

`GET /.well-known/topology-auth` publishes the issuer, the audience and the endpoints, and nothing else. The
[`topology` command](cli.md) reads it.

## 2. Developers sign in

```sh
topology login --gateway https://gateway.example.com
topology configure claude-code --write     # or codex, opencode, copilot-byok, cline
```

Claude Code speaks `POST /v1/messages` and Codex `POST /v1/responses`. Both pass through the same privacy pipeline as chat
completions, and any backend with the capability `chat` can serve them:

| Backend | `/v1/messages` | `/v1/responses` |
|---|---|---|
| `protocol: anthropic`, capability `messages` | as it is | |
| `protocol: openai`, capability `chat` | translated to chat completions | translated to chat completions |
| `protocol: openai`, capability `messages` | translated to chat completions | |
| `protocol: openai`, capability `responses` | | as it is |

An empty cell means that the capability alone does not serve that API. A backend can have several.

Conversations that only a provider knows do not work: responses that it stores (`previous_response_id`, `conversation`, `background`),
files that a message names instead of bringing them, and `mcp_servers` and `container` of `/v1/messages`. The gateway refuses these with
`400` and says why. Tools that the provider runs, such as `web_search`, `file_search` and `mcp` of `/v1/responses`, reach a backend that
speaks the API itself. The provider then calls the servers and reads the stored files that they name, and the gateway cannot inspect what
they exchange. A translation leaves out these tools, and what else chat completions do not know, such as `top_k`.

Agents send the thinking of the model back with each turn. An address, an IP or a number that the model itself wrote there is redacted
like everything else, although the provider signed the text. A provider that checks the signature may then refuse the request. The ways
out are `pii.redact: false`, or a backend with `local: true` together with `pii.skipForLocalBackends: true`.

Claude Code asks for up to 32,000 tokens of output. The cost guard counts the worst case, so with expensive models the default cap of
1 USD per request can refuse it: raise `maxReqCostUSD` in the `TeamPolicy`.

## 3. Teams

```yaml
apiVersion: topology.theunixroot.dev/v1alpha1
kind: TeamPolicy
metadata: {name: backend-team}
spec:
  priority: 100
  match:
    oidcGroups: [eng-backend, eng-data]
  access:
    maxTier: xl
    allowedEndpoints: [chat, responses, messages]
    maxReqCostUSD: 0.75
```

- A user has exactly one policy: of those that match, the one with the lowest `priority`, then the first name.
- `match.default: true` takes everybody else, callers with an API key included. Without a default policy, people whom no policy matches
  get `403 team_required`, and callers with an API key have no limits. A gateway without policies limits nobody.
- `teamPolicySelector` of the gateway selects policies by label. Omitted, it selects all of the namespace.
- The gateway chooses the model of every request of a team: fields such as `models` and `fallbacks`, with which some providers try
  other models, are removed. Inline requests of `/v1/batches` get the model of the chosen backend. A batch of an uploaded file is refused
  when the team has a tier limit below `xxl`, and every provider batch when it has `allowedDomains`; `/v1/batch/tasks` works with both.
- A tool that runs at the provider with a model of its own, such as `tools[].model` of an image tool, gets `403 tier_not_allowed` when
  the team has a tier limit: nobody knows the tier of that model. Fields such as `analysis_models` count too. Tools of the client are not affected.
- With `allowedEndpoints`, a batch of `/v1/batches` needs `batch` and also the endpoint of its requests, such as `chat`. A batch of an
  uploaded file has to name it in `endpoint`, and is refused without it.
- Stored tasks follow the policy of the moment in which they run. When it was removed or renamed, the default policy takes them, and
  without one they fail with `team_required`.
- An invalid policy never moves its members to another one: its last valid version stays. If there was none, they are refused.
- Answers say `X-Topology-Team`, `X-Topology-Effective-Max-Tier` and `X-Topology-Budget-State`.

## 4. Budgets

```yaml
kind: TopologyGateway
spec:
  budgets:
    enabled: true
    prometheusURL: http://prometheus-operated.monitoring.svc:9090   # or Mimir, Thanos, VictoriaMetrics
    onMetricsUnavailable: keep-last
---
kind: TeamPolicy
spec:
  budget: {enabled: true, window: 24h, limitUSD: 50, softThresholdPct: 80, softAction: downgrade-to-tier, softMaxTier: base}
```

The pods count the cost of each answer in `topology_gateway_cost_usd_total`, from the prices of the backends (`pricing`). Every
`evaluationIntervalSeconds` the operator asks Prometheus for the sum of the window, decides, and writes the decision into the
ConfigMap. The pods load it without a restart, in about a minute.

| State | From | What happens |
|---|---|---|
| `normal` | | |
| `soft-degraded` | `softThresholdPct`, 80 | `downgrade-to-tier` (up to `softMaxTier`), `local-only` or `alert-only` |
| `hard-blocked` | `hardThresholdPct`, 100 | `block-429`: `429 budget_exceeded` with `X-Should-Retry: false`; or `local-only` |
| `metrics-unavailable` | Prometheus gives no usable answer | `allow` lifts the limits, `degrade-to-local` leaves the local backends. The default `keep-last` keeps the last decision instead, also after a restart of the operator |

```
$ kubectl get teampolicies
$ curl -s localhost:9090/api/v1/teams | jq '.items[] | {name, budget}'
```

What to know before you rely on it:

- **A budget is a brake, not a wall.** It can be overrun by what a team spends during one scrape, one evaluation and the update of the
  ConfigMap. For a hard limit per request use `maxReqCostUSD`.
- **Prometheus must scrape the pods**, those of the batch store included (port 9090 of both; the `ServiceMonitor` of the gateway covers
  them). When it has no data of a gateway, `onMetricsUnavailable` applies and the condition `BudgetEvaluated` says `NoData`. Only a new
  gateway gets ten minutes for its first scrape.
- **Budgets outlive other mistakes.** A gateway with an invalid spec, a configuration that is too large or a `Secret` that cannot be read
  keeps the last good one, and its budgets go on in it. Only an error in `spec.budgets` or `teamPolicySelector` stops them: the last decisions stay in force, and the
  status of the policies and the alert `TopologyGatewayBudgetsNotEvaluated` say so. A policy that you add, rename or remove, and a budget
  that you turn off, waits until the gateway can publish again: until then the pods keep the old team with its last decision.
- **Prometheus needs persistent storage.** One that starts empty reports 0 as soon as it scrapes again, and every team is free.
- Calls without a usage report are charged by an estimate, those that the client abandoned or that timed out included.
- Use one Prometheus, or an endpoint that removes the duplicates of a highly available pair: otherwise everything counts twice.
- The window slides. A blocked team is free again when older spending leaves it, or when you raise `limitUSD`.
- For `7d` and `30d`, install the chart with `metrics.prometheusRule.enabled=true` and set `useRecordingRule: true` once the rule has run
  for the whole window: before that it counts too little. The same option brings seven alerts for budgets and sign-in.
- `metrics.includeUserLabel: true` adds the user to the cost metric. It is off by default because names are personal data and every one
  is a new series. A new series shows 0 the first time that it is read, because `increase()` needs a sample to start from. Whoever reads
  `/metrics` first gets that 0: with two Prometheus servers, or after a look with `curl`, the other one misses what the user had spent.
- Backends without `pricing` cost nothing. Jobs of `/v1/batches` run at the provider, which does not report
  their cost to the gateway: an estimate for one request is counted. Leave `batch` out of `allowedEndpoints` where that matters.

## Upgrade from v0.1

Helm does not update CRDs. Apply them before you upgrade the chart:

```sh
kubectl apply --server-side --force-conflicts -f charts/topology-gateway-operator/crds
```

Without `--force-conflicts` it fails halfway, because the CRDs still belong to Helm.

Objects of v0.1 work without a change. `topology_gateway_cost_usd_total` has new labels: `gateway`, `namespace`, `team` and `tier`.
Do not run gateway images that are older than the operator. The pods of an existing gateway roll once, to the new image, and so does its
batch store, which now serves its metrics on port 9090; a second `NetworkPolicy` opens that port only.

`/v1/responses` and `/v1/messages` are on after the upgrade, for every caller and with the chat backends that you have. Set
`spec.endpoints.responses` and `spec.endpoints.messages` to `false` to keep them off.

### Going back to v0.1

v0.1 does not know `gatewayAuth.oidc`, `TeamPolicy` and budgets, and ignores them. **A gateway that only has `oidc` is then open to
everybody.** Before `helm rollback`, set `gatewayAuth.enabled: true` on it, or delete it:

- Without `apiKeySecretRef`, v0.1 reports `InvalidSpec` and leaves the running pods alone. They go on checking tokens, with the last
  configuration and the last decisions about budgets.
- With `apiKeySecretRef`, v0.1 takes the gateway over: the keys open it without any team limit, and tokens get `401`.

The CRDs stay as they are. v0.1 leaves out the backends with the capabilities `messages` or `responses`.
