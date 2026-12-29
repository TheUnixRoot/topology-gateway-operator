# STATE

`v0.1.0` and `v0.2.0` are released from `main`. Read the decisions below first.

## V2 plan (`v0.2.0`)

| Milestone | State |
|---|---|
| V2-H0 Baseline, plan, shared contracts | done |
| V2-H1 OIDC/JWT and TeamPolicy in the data plane | done |
| V2-H2 `POST /v1/responses` and `POST /v1/messages` | done |
| V2-H3 `TeamPolicy` CRD, budgets from Prometheus | done |
| V2-H4 `topology` CLI | done |
| V2-H5 `bench/` against LiteLLM | done; LiteLLM itself not measured |
| V2-H6 kind e2e, CI, three adversarial rounds | done |
| V2-H7 Verification, documents, `DONE_V2.flag` | done |

Baseline: `go test -race ./...` of `v0.1.0` passes on the branch, 21 packages.
Final: 726 tests with `-race`, coverage 94.8 %, 108 checks on kind, local benchmark; the figures are in README.md under "Verified results".
No test of v0.1 was removed. Those that count kinds, webhooks, routes or labels of the cost metric were adapted to v0.2.
Left to the maintainer: `bench/run-vs-litellm.sh` on a machine that can pull LiteLLM.

| Path | Content |
|---|---|
| `internal/auth/` | Stateless JWT verifier, JWKS cache (one fetch at a time, cooldown for unknown keys), identity, team of a caller |
| `internal/protocol/` | `Dialect`, the contract between the pipeline and the APIs of coding agents |
| `internal/protocol/responses/` | OpenAI Responses API: validation, translation to and from chat, SSE |
| `internal/protocol/messages/` | Anthropic Messages API: the same, plus native backends |
| `internal/budget/` | PromQL client and queries, thresholds, `onMetricsUnavailable`, periodic evaluator |
| `cmd/topology/`, `internal/cli/` | Developer CLI: `login`, `token`, `configure`, `whoami` |
| `bench/` | Open-loop generator, mock upstream, LiteLLM comparison |

V2 decisions:

- The operator evaluates budgets and publishes a decision per team (`config.TeamBudget`). The data plane applies it and never adds up
  spending, so it needs no shared store. A budget can be overrun by what is spent during one scrape and one evaluation interval.
- A user takes exactly one TeamPolicy: the matching one with the lowest priority, then by name. OIDC users that match none, when
  policies exist and none is the default, get 403. Callers with an API key only take the default policy.
- With OIDC the gateway keys open the port only with `allowAPIKeyFallback`; they always protect the batch store.
- The dialects have no pipeline of their own. The guard reads the native body; the router reads its translation to chat.
- `topology_gateway_cost_usd_total` gets the labels `gateway, namespace, team, tier`, as V2 asks for. The two V1 assertions on its exact
  text were adapted, and the two that count CRDs (7) and webhooks (14); every other V1 test is unchanged.
- A data-plane image must not be older than the operator: `gateway.yaml` is parsed strictly.
- An empty answer of Prometheus means that the data is missing, never 0 USD: every gateway exports a series for every team.
- The batch store serves the metrics of its own costs on `:9090`, and nothing else there.
- Costs of a team without a usage report are estimated, abandoned calls included. Without a team, V1 accounting stays.
- The tool loop guard counts since the last call that was new. It compares no results: timings make equal ones differ.
- In the agent APIs, everything that the guard does not know is read as data.
- The Art. 9 detector never lets through a statement that v0.1 refused, but for whole phrases of a closed list (`technical` in
  rules.json) and names of authors in mail headers. Do not add rules about the words near a term: two rounds of them each opened leaks.
  A given name of the embedded list with a verb is a personal context; other names are not.
- Credentials are found by a second pass (`secrets.go`, `words.go`) that only adds: its matches are merged with those of the first one, and a type
  that says who somebody is wins. There is no rule for random text without a name or a known prefix: agents send hashes and ids all the time.
  A match never crosses the end of a JSON string. Text decoded from escapes has lost that border, so it is stricter there.
  Values with quotes, backslashes or line breaks remember how they were written (`restore.go`), and are written anew for the place they go back to.
- Budgets go on while a configuration cannot be published: only the decisions change in the last good one.

Adversarial round 1 (identity, privacy, budgets, CLI and API): 37 findings, 35 real, each fixed with a regression test. The other two were
an intended behaviour and a documented limit.

Adversarial round 2 (the fixes of round 1, and the real clients: Codex 0.180.0, Claude Code 2.1.358, the Python SDKs openai 3.76.1 and
anthropic 2.25.0, against mock providers): 24 findings, 23 real, each fixed with a regression test, but for one that is a documented limit
(signed thinking that is redacted).

Adversarial round 3 (only the fixes of round 2, and the documents): 13 findings, 12 real, all fixed. Six of them were statements about
people that the Art. 9 fixes of round 2 had let through although V1 refused them.
A last comparison with v0.1 still found such statements, so the rules about neighbouring words were replaced by the closed list. Of
614,975 generated and written texts, all that v0.1 refused and that pass now contain a phrase of the list or a name in a mail header or
an address. Of 3,000 source files with an address, v0.1 refuses 21 and this version 17.

## V1 (`v0.1.0`)

| Milestone | State |
|---|---|
| H0 Workspace and toolchain | done |
| H1 `internal/guard` | done |
| H2 `router`, `vsr`, `cards`, `upstream` | done |
| H3 Data plane, batch, admin API | done |
| H4 API types, CRDs, RBAC | done |
| H5 Reconcilers, webhooks, operator | done |
| H6 envtest suite | done |
| H7 Images, chart, samples, CI, kind e2e | done |
| H8 Adversarial review, README | done |

## Verified on 2026-12-26

| Check | Result |
|---|---|
| `go test -race ./...` with envtest | 416 tests (832 with subtests), 21 packages, 0 failed, 0 skipped, 2 min 9 s |
| Statement coverage of `cmd` and `internal` | 95.5 % by all tests (`-coverpkg`), 94.0 % when each package only counts its own |
| `scripts/e2e-kind.sh` | 71 passed, 0 failed, 2 min 59 s |
| `gofmt -l .`, `go vet ./...`, `make check-drift`, `make check-leaks`, `make helm-lint` | clean |
| Images | gateway 28.6 MB, operator 51.7 MB |

Do not combine `-race` with `-cover`: the scanners of `internal/guard` then run some 40 times slower and hit the test timeout.

Adversarial review: three rounds with 63, 20 and 7 findings (the first with duplicates), all fixed, each code defect with a
regression test.

Not tested: live providers, cert-manager, a real autoscaler, running the arm64 images.

## Toolchain (checked on the build machine)

| Tool | Version |
|---|---|
| go | 1.27.5 linux/amd64 |
| docker | 29.10.2 |
| kubectl / envtest | 1.38.0 (`./bin/envtest`) |
| controller-gen | v0.23.0 (`./bin`) |
| setup-envtest | controller-runtime v0.25.3 (`./bin`) |
| helm | v3.22.2 (`./bin`) |
| kind | v0.33.0 (`./bin`), node image `kindest/node:v1.34.0` |

kind inside a container without `CAP_SYS_RESOURCE` needs `restrict_oom_score_adj = true` in the containerd config of the
node; otherwise no pod sandbox starts. `scripts/e2e-kind.sh` sets it.

## Key decisions

- `gateway.yaml` (`internal/config`) is the only contract between both planes. It names secret files, never their content.
- Omitted `domainSelector` and `factualCardSelector` select every object of the namespace. Adapters come from the selected domains;
  `loraSelector` adds others.
- `questions` of System 1 requests is an object keyed by question id, as in the public API, with the types
  `choice`, `score`, `noul` and `box`.
- Passthrough credentials go to one origin per gateway (`GatewayConfig.ForeignPassthrough`). Stored tasks never use them.
- The tenant is an HMAC of the API key and `X-Tenant-Id`; provider batches carry a tag derived from it in their metadata.
- Embedding calls have a circuit of their own, so that routing can never take the chat down.
- A lost or invalid GuardPolicy publishes the stricter of the last good one and the defaults.
- The operator neither adopts nor uses objects it does not own. With a foreign ConfigMap it removes the gateway pods.
- Memory of the data plane: 256 MiB for what requests hold, 256 MiB for the work on them, then `503 gateway_busy`.
- An off-peak task that finds its window closed, its backend full or its circuit open goes back to the queue with its attempt. The
  store looks for due work once a minute; the CronJob is an additional trigger.
