# Changelog

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). The API is `v1alpha1`: it can still change between minor versions.

## [Unreleased]

### Added

- **Credentials.** The PII guard finds the keys of more than 60 services (Google, Slack, GitLab, Stripe, Hugging Face, npm, Entra ID, Vault
  and others), private keys in PEM, and passwords and tokens that the text names: `DB_PASSWORD=...`, "la contraseña es ...", `密码是...`,
  `Authorization: Basic ...`, `curl -u name:...`, `postgres://name:...@host`, `{"password": "..."}` in the input of a tool. They become
  `[PII:SECRET_KEY_N]`, as API keys did before, and are put back in the answer. Quotes, backslashes and line breaks in them are written as
  the place needs it that they go back to: an answer, JSON, code, a shell or the argument of a tool. The rules are adapted from
  [privacy-filter](https://github.com/packyme/privacy-filter) by PackyMe and from [gitleaks](https://github.com/gitleaks/gitleaks); see
  [THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). Random samples of 109 of the 221 rules with a pattern are found by their format alone,
  and of 186 when the name in front says what they are (`DATADOG_ACCESS_TOKEN=...`). Before, it was 8.
- What a provider reads itself keeps these credentials: the URL of an image or a file, and the `headers` and `authorization` of an `mcp` tool.
  `sk-`, GitHub and AWS keys and JWTs are redacted there too, as in `v0.2.0`.
- Chinese resident IDs and mobile phones with their country code, as `CN_RESIDENT_ID` and `PHONE_CN`. Like other personal numbers, they say
  who a text is about, so a request with one of them and Art. 9 data is refused.

### Changed

- Numbers and keys that touch Chinese, Japanese or Korean text are found. These languages write no blanks.
- The images contain the license and the notices of third parties in `/licenses`.

### Fixed

- A text of a few hundred KB with many `&#92;` and `+` kept the PII guard busy for seconds: 96 KB took one second in `v0.2.0`, and now 6 ms.

## [0.2.0] - 2026-12-27

Single sign-on, teams with budgets, and the APIs of coding agents. Still no database, no Redis and no `Secret` per person.

### Added

- **Single sign-on.** `spec.gatewayAuth.oidc` accepts the tokens of any OpenID Connect provider (Keycloak, Entra ID, Okta and others) and
  verifies them in memory.
- **`TeamPolicy`**, the seventh kind: which tiers, domains and endpoints a group may use, the highest cost of one request, and a budget.
- **Budgets.** The operator asks Prometheus for the cost of each team. At 80 % the gateway lowers the tier or stays on local backends, at
  100 % it answers `429 budget_exceeded`. No pod restarts for it.
- **`POST /v1/responses` and `POST /v1/messages`** (with `count_tokens`) for Codex, Claude Code and other agents. They go through the same
  pipeline as chat completions, streams included, and any chat backend can serve them. `protocol: anthropic` backends are new.
- **`topology`**, a command for Linux, macOS and Windows: `login` with PKCE or a device code, `token`, `configure` for Claude Code, Codex,
  OpenCode, Copilot and Cline, `whoami` and `logout`.
- `GET /api/v1/teams` and `GET /.well-known/topology-auth`; an optional `PrometheusRule` in the chart; a load and privacy
  [benchmark](bench/README.md); guides for [teams and budgets](docs/enterprise.md), the [command](docs/cli.md) and
  [LiteLLM](docs/litellm-coexistence.md).

### Changed

- `topology_gateway_cost_usd_total` has the labels `gateway`, `namespace`, `team`, `tier` and `backend`. Rules that select it by name
  only must aggregate.
- The tool loop guard starts to count again when an agent makes a call that is new. Before, an agent that ran the same test command after
  every edit was cut. Repeated calls and cycles of the same few calls are still cut.
- `request_cost_exceeded` and `tool_loop_detected` carry `X-Should-Retry: false`: the same request can never pass.

### Fixed

- Personal data passed unredacted in base64 text with blanks or extra padding, and tool results that are JSON objects were not read
  completely.
- The Art. 9 detector missed plain sentences about a named person ("David is HIV positive") and members of "a trade union". It no longer
  refuses a closed list of technical phrases, such as "framework-agnostic" or "converting to int", nor names of authors in mail headers.
- Generated images and images in the results of MCP tools were read as text.
- The status of a gateway could be rewritten without end when a cache returned its objects in another order.

### Upgrade

Helm does not update CRDs: apply them first with `--force-conflicts`, as [the guide](docs/enterprise.md#upgrade-from-v01) says. Objects of
v0.1 work without a change. Do not run gateway images that are older than the operator.

`/v1/responses` and `/v1/messages` are on after the upgrade; `spec.endpoints.responses` and `spec.endpoints.messages` switch them off.

v0.1 does not know single sign-on: read [Going back to v0.1](docs/enterprise.md#going-back-to-v01) before a rollback, or a gateway that only
has `oidc` is open to everybody.

### Verified

- 726 tests, 1,832 with subtests, under the race detector and with envtest: 0 failed.
- Statement coverage 94.8 % when each package only counts its own tests.
- 108 end-to-end checks on a kind cluster, with a mock provider, identity provider and Prometheus: 0 failed.
- Three rounds of adversarial review and a last comparison of the Art. 9 detector with v0.1. Each code defect has a regression test.
- [Benchmark](bench/RESULTS_LOCAL.md) on loopback, at 100 requests per second: the whole pipeline adds 0.7 to 1.0 ms at the median. None of
  8,070 requests with personal values reached the upstream raw.
- Images: gateway 29.5 MB, operator 52.1 MB (amd64).

### Known limits

- LiteLLM was not measured, only this gateway. `bench/run-vs-litellm.sh` has not run with the real containers yet.
- The savings in the benchmark are a model with example prices, not an invoice.
- The Art. 9 detector knows some 400 given names. With other names, a statement needs another sign that it is about a person.
- Budgets follow Prometheus: a team can go over its limit until the next scrape and evaluation.
- Not tested: live providers, a real identity provider or Prometheus server, cert-manager, a real autoscaler, the arm64 images, and a
  real sign-in with `topology` on macOS and Windows, where CI runs its tests.

## [0.1.0] - 2026-12-26

First release: a Kubernetes operator that runs stateless, privacy-first LLM gateways in front of any OpenAI-compatible endpoint.

### Custom resources

Six kinds in `topology.theunixroot.dev/v1alpha1`: `TopologyGateway`, `InferenceBackend`, `Domain`, `FactualCard`, `LoRAAdapter`
and `GuardPolicy`.

### System 0 data plane

- Redacts personal data before a request leaves the pod and restores it in the answer, also across the events of a stream.
- Refuses GDPR Art. 9 data with `451`, or keeps it on local backends.
- Chooses domain, tier, facts and adapter by keywords and vectors, never by asking a language model.
- Caps loops and worst-case cost, limits its own memory, and fails over between backends with a circuit breaker each.
- Reloads its configuration without a restart, and optionally stores redacted tasks for an off-peak window.

### Endpoints

- `:8080`: `/v1/chat/completions`, `/v1/chat/routing-preview`, `/v1/systemone` and its alias `/v1/decisions`,
  `/v1/images/generations`, `/v1/batches`, `/v1/batch/tasks` and `/v1/models`.
- `:9090`: headless admin API `/api/v1/*` described by an OpenAPI 3.1 document, a live event stream at `/api/v1/events/stream`,
  Prometheus metrics and probes. There is no UI.

### Fixed before the release

Three rounds of adversarial review, each code defect with a regression test. The findings that mattered most:

- Personal data passed unredacted inside escaped JSON and in Latin-1 and UTF-16 text files.
- With passthrough authentication, the credential of a client could reach a second provider. Now it goes to one only.
- Off-peak tasks were lost when the window of their backend was closed.
- Pods could run with a ConfigMap that does not belong to the gateway, which could send tokens elsewhere. Now they are removed, and
  the conditions and events give the command to recover.

### Verified

- 416 tests, 832 with subtests, under the race detector and with envtest: 0 failed.
- Statement coverage 95.5 % by all tests, 94.0 % when each package only counts its own.
- 71 end-to-end checks on a kind cluster, with mock providers: 0 failed.
- Images: gateway 28.6 MB, operator 51.7 MB (amd64).

### Known limits

- The detectors are lexical. Images, audio, PDF and files uploaded directly to a provider are not inspected.
- Not tested: live providers, cert-manager, a real autoscaler, and running the arm64 images.

[0.2.0]: https://github.com/TheUnixRoot/topology-gateway-operator/releases/tag/v0.2.0
[0.1.0]: https://github.com/TheUnixRoot/topology-gateway-operator/releases/tag/v0.1.0
