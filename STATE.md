# STATE

Resume here: read this file, continue with the first milestone that is not done.

| Milestone | State |
|---|---|
| H0 Workspace and toolchain | done |
| H1 `internal/guard` | in progress |
| H2 `router`, `vsr`, `cards`, `upstream` | in progress |
| H3 Data plane, batch, admin API | in progress |
| H4 API types, CRDs, RBAC | in progress (types and CRDs generated) |
| H5 Reconcilers, webhooks, operator | in progress |
| H6 envtest suite | pending |
| H7 Images, chart, samples, CI, kind e2e | in progress |
| H8 Adversarial review, README, DONE.flag | pending |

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
- Omitted label selectors select every object of the namespace, so the quickstart needs no labels.
- `questions` of System 1 requests is an object keyed by question id, as in the public API, with the types
  `choice`, `score`, `noul` and `box`.
