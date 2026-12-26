# Changelog

The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/), and versions follow
[Semantic Versioning](https://semver.org/). The API is `v1alpha1`: it can still change between minor versions.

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

[0.1.0]: https://github.com/TheUnixRoot/topology-gateway-operator/releases/tag/v0.1.0
