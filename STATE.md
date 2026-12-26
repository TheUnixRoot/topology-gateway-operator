# STATE

All milestones are done and frozen as `v0.1.0`. For later work, read the decisions below first.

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
