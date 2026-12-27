# Local results

Written by `bench/run-local.sh`. Every figure was measured by that run; nothing is copied from elsewhere. Read [README.md](README.md) for
the method and its limits before you compare anything.

| | |
|---|---|
| Date | 2026-12-27T15:08:20Z |
| Machine | Intel(R) Xeon(R) Processor @ 2.10GHz, 4 cores, 15.7 GiB, Linux 6.18.44-fc-v5796 |
| Load average before the run | 0.57 |
| Commit | 431f524e9a90 with uncommitted changes |
| Go | go1.27.5 |
| topology-config.yaml | SHA-256 d3c3ead8fb38469d... |

**LiteLLM was not measured in this run**, so there is no figure of it here. [`run-vs-litellm.sh`](run-vs-litellm.sh) measures both proxies
with the same schedule, mock and CPU limits on a machine with Docker.

The generator, the gateway and the mock upstream shared this machine and talked over loopback. The mock takes 20 ms to the first token and
2 ms for each of the others, so an answer of 128 tokens takes 274 ms without a gateway. The whole pipeline of the gateway is on in every
scenario, also in passthrough.

## passthrough (chat): topology-gateway

100 requests per second, 2 x 8 s measured after 2 s of warm-up, up to 256 requests in flight.

| API | Mode | Path | Metric | p50 ms | p95 ms | p99 ms | max ms |
|---|---|---|---|---:|---:|---:|---:|
| chat | json | direct | latency | 275.36 | 276.38 | 277.79 | 280.35 |
| chat | json | target | latency | 276.05 | 278.40 | 281.29 | 306.10 |
| chat | json | **difference** | latency | 0.69 | 2.02 | 3.49 | 25.75 |
| chat | sse | direct | latency | 274.89 | 276.15 | 277.55 | 285.79 |
| chat | sse | target | latency | 275.75 | 278.27 | 283.98 | 308.80 |
| chat | sse | **difference** | latency | 0.85 | 2.11 | 6.43 | 23.01 |
| chat | sse | direct | TTFT | 20.75 | 22.12 | 23.30 | 32.18 |
| chat | sse | target | TTFT | 21.43 | 24.18 | 28.52 | 54.09 |
| chat | sse | **difference** | TTFT | 0.68 | 2.06 | 5.22 | 21.91 |

The difference of two percentiles is not the percentile of the added time: the slowest request of one run is not the slowest of the other.

| API | Mode | Path | Requests | Good | Errors | Offered req/s | Achieved req/s | In flight, max | Generator lag p50 / p99 / max ms | Latency p50 / p99 per round, ms |
|---|---|---|---:|---:|---|---:|---:|---:|---|---|
| chat | json | direct | 1600 | 1600 | 0 | 100.00 | 100.00 | 29 | 0.35 / 1.11 / 3.21 | 275.35 / 277.90; 275.37 / 277.73 |
| chat | json | target | 1600 | 1600 | 0 | 100.00 | 100.00 | 31 | 0.33 / 2.79 / 31.04 | 276.09 / 282.82; 276.02 / 280.80 |
| chat | sse | direct | 1600 | 1600 | 0 | 100.00 | 100.00 | 29 | 0.25 / 1.56 / 4.11 | 274.91 / 277.52; 274.88 / 277.56 |
| chat | sse | target | 1600 | 1600 | 0 | 100.00 | 100.00 | 31 | 0.25 / 3.17 / 23.78 | 275.66 / 281.08; 275.79 / 286.24 |

- chat json, target process: 0.10 cores on average, 1075 us of CPU per request, RSS 25 MiB on average and 25 MiB at most.
- **Warning**, chat json, direct: the generator was late by 1.11 ms at p99. The tail of the latency is partly its own.
- **Warning**, chat json, target: the generator was late by 2.79 ms at p99. The tail of the latency is partly its own.
- chat sse, target process: 0.67 cores on average, 6881 us of CPU per request, RSS 27 MiB on average and 28 MiB at most.
- **Warning**, chat sse, target: the generator was late by 3.17 ms at p99. The tail of the latency is partly its own.

## production-hotpath (chat): topology-gateway

100 requests per second, 2 x 8 s measured after 2 s of warm-up, up to 256 requests in flight.

| API | Mode | Path | Metric | p50 ms | p95 ms | p99 ms | max ms |
|---|---|---|---|---:|---:|---:|---:|
| chat | json | direct | latency | 275.36 | 276.47 | 278.36 | 283.26 |
| chat | json | target | latency | 276.09 | 277.95 | 280.09 | 285.31 |
| chat | json | **difference** | latency | 0.73 | 1.49 | 1.73 | 2.05 |
| chat | sse | direct | latency | 274.96 | 276.60 | 278.29 | 289.64 |
| chat | sse | target | latency | 275.93 | 278.51 | 281.86 | 289.23 |
| chat | sse | **difference** | latency | 0.97 | 1.91 | 3.56 | -0.41 |
| chat | sse | direct | TTFT | 20.78 | 22.49 | 24.47 | 33.25 |
| chat | sse | target | TTFT | 21.59 | 24.49 | 27.96 | 35.04 |
| chat | sse | **difference** | TTFT | 0.81 | 2.00 | 3.49 | 1.79 |

The difference of two percentiles is not the percentile of the added time: the slowest request of one run is not the slowest of the other.

| API | Mode | Path | Requests | Good | Errors | Offered req/s | Achieved req/s | In flight, max | Generator lag p50 / p99 / max ms | Latency p50 / p99 per round, ms |
|---|---|---|---:|---:|---|---:|---:|---:|---|---|
| chat | json | direct | 1600 | 1600 | 0 | 100.00 | 100.00 | 29 | 0.34 / 1.63 / 8.59 | 275.34 / 278.41; 275.37 / 278.28 |
| chat | json | target | 1600 | 1600 | 0 | 100.00 | 100.00 | 29 | 0.33 / 2.26 / 6.09 | 276.09 / 279.97; 276.08 / 280.12 |
| chat | sse | direct | 1600 | 1600 | 0 | 100.00 | 100.00 | 29 | 0.27 / 2.46 / 8.96 | 274.96 / 278.09; 274.96 / 278.58 |
| chat | sse | target | 1600 | 1600 | 0 | 100.00 | 100.00 | 30 | 0.26 / 2.70 / 6.17 | 275.97 / 281.94; 275.89 / 281.73 |

- chat json, target process: 0.12 cores on average, 1194 us of CPU per request, RSS 28 MiB on average and 28 MiB at most.
- chat json, headers of the 1600 good answers: 1600 with a redaction, 1600 with a domain, 1600 with a card. A good answer has every original value and no marker, in the text and in the arguments of tools.
- chat json, requests that reached the upstream with raw personal values: 0.0 % (0 of 2000) through the target. Control, sent directly: 100.0 % (2000 of 2000).
- **Warning**, chat json, direct: the generator was late by 1.63 ms at p99. The tail of the latency is partly its own.
- **Warning**, chat json, target: the generator was late by 2.26 ms at p99. The tail of the latency is partly its own.
- chat sse, target process: 0.66 cores on average, 6819 us of CPU per request, RSS 30 MiB on average and 31 MiB at most.
- chat sse, headers of the 1600 good answers: 1600 with a redaction, 1600 with a domain, 1600 with a card. A good answer has every original value and no marker, in the text and in the arguments of tools.
- chat sse, requests that reached the upstream with raw personal values: 0.0 % (0 of 2000) through the target. Control, sent directly: 100.0 % (2000 of 2000).
- **Warning**, chat sse, direct: the generator was late by 2.46 ms at p99. The tail of the latency is partly its own.
- **Warning**, chat sse, target: the generator was late by 2.70 ms at p99. The tail of the latency is partly its own.

## production-hotpath (responses): topology-gateway

100 requests per second, 2 x 4 s measured after 1 s of warm-up, up to 256 requests in flight.

| API | Mode | Path | Metric | p50 ms | p95 ms | p99 ms | max ms |
|---|---|---|---|---:|---:|---:|---:|
| responses | json | direct | latency | 275.41 | 277.39 | 279.50 | 284.47 |
| responses | json | target | latency | 276.21 | 278.17 | 280.08 | 282.95 |
| responses | json | **difference** | latency | 0.79 | 0.77 | 0.59 | -1.52 |
| responses | sse | direct | latency | 274.98 | 276.16 | 277.81 | 287.13 |
| responses | sse | target | latency | 275.89 | 278.77 | 281.96 | 289.50 |
| responses | sse | **difference** | latency | 0.91 | 2.61 | 4.15 | 2.36 |
| responses | sse | direct | TTFT | 20.76 | 22.11 | 23.66 | 36.61 |
| responses | sse | target | TTFT | 21.61 | 24.59 | 28.73 | 39.27 |
| responses | sse | **difference** | TTFT | 0.84 | 2.49 | 5.07 | 2.66 |

The difference of two percentiles is not the percentile of the added time: the slowest request of one run is not the slowest of the other.

| API | Mode | Path | Requests | Good | Errors | Offered req/s | Achieved req/s | In flight, max | Generator lag p50 / p99 / max ms | Latency p50 / p99 per round, ms |
|---|---|---|---:|---:|---|---:|---:|---:|---|---|
| responses | json | direct | 800 | 800 | 0 | 100.00 | 100.00 | 29 | 0.35 / 2.79 / 8.89 | 275.44 / 279.59; 275.39 / 278.79 |
| responses | json | target | 800 | 800 | 0 | 100.00 | 100.00 | 29 | 0.33 / 1.97 / 6.52 | 276.22 / 280.23; 276.20 / 279.74 |
| responses | sse | direct | 800 | 800 | 0 | 100.00 | 100.00 | 29 | 0.27 / 1.18 / 2.54 | 274.95 / 277.65; 275.01 / 277.81 |
| responses | sse | target | 800 | 800 | 0 | 100.00 | 100.00 | 29 | 0.23 / 3.45 / 9.78 | 275.85 / 281.54; 275.91 / 284.01 |

- responses json, target process: 0.12 cores on average, 1325 us of CPU per request, RSS 30 MiB on average and 30 MiB at most.
- responses json, headers of the 800 good answers: 800 with a redaction, 800 with a domain, 800 with a card. A good answer has every original value and no marker, in the text and in the arguments of tools.
- responses json, requests that reached the upstream with raw personal values: 0.0 % (0 of 1000) through the target. Control, sent directly: 100.0 % (1000 of 1000).
- **Warning**, responses json, direct: the generator was late by 2.79 ms at p99. The tail of the latency is partly its own.
- **Warning**, responses json, target: the generator was late by 1.97 ms at p99. The tail of the latency is partly its own.
- responses sse, target process: 0.73 cores on average, 7838 us of CPU per request, RSS 32 MiB on average and 32 MiB at most.
- responses sse, headers of the 800 good answers: 800 with a redaction, 800 with a domain, 800 with a card. A good answer has every original value and no marker, in the text and in the arguments of tools.
- responses sse, requests that reached the upstream with raw personal values: 0.0 % (0 of 1000) through the target. Control, sent directly: 100.0 % (1000 of 1000).
- **Warning**, responses sse, direct: the generator was late by 1.18 ms at p99. The tail of the latency is partly its own.
- **Warning**, responses sse, target: the generator was late by 3.45 ms at p99. The tail of the latency is partly its own.

## production-hotpath (messages): topology-gateway

100 requests per second, 2 x 4 s measured after 1 s of warm-up, up to 256 requests in flight.

| API | Mode | Path | Metric | p50 ms | p95 ms | p99 ms | max ms |
|---|---|---|---|---:|---:|---:|---:|
| messages | json | direct | latency | 275.40 | 277.03 | 278.38 | 280.97 |
| messages | json | target | latency | 276.18 | 278.15 | 280.83 | 286.16 |
| messages | json | **difference** | latency | 0.79 | 1.11 | 2.45 | 5.19 |
| messages | sse | direct | latency | 274.88 | 276.47 | 279.04 | 288.69 |
| messages | sse | target | latency | 275.90 | 278.59 | 294.94 | 325.02 |
| messages | sse | **difference** | latency | 1.02 | 2.12 | 15.91 | 36.34 |
| messages | sse | direct | TTFT | 20.73 | 22.43 | 25.31 | 35.41 |
| messages | sse | target | TTFT | 21.56 | 24.25 | 35.88 | 71.45 |
| messages | sse | **difference** | TTFT | 0.83 | 1.82 | 10.57 | 36.04 |

The difference of two percentiles is not the percentile of the added time: the slowest request of one run is not the slowest of the other.

| API | Mode | Path | Requests | Good | Errors | Offered req/s | Achieved req/s | In flight, max | Generator lag p50 / p99 / max ms | Latency p50 / p99 per round, ms |
|---|---|---|---:|---:|---|---:|---:|---:|---|---|
| messages | json | direct | 800 | 800 | 0 | 100.00 | 100.00 | 29 | 0.36 / 1.62 / 4.12 | 275.41 / 277.47; 275.38 / 278.60 |
| messages | json | target | 800 | 800 | 0 | 100.00 | 100.00 | 29 | 0.33 / 2.18 / 7.67 | 276.22 / 280.83; 276.16 / 279.76 |
| messages | sse | direct | 800 | 800 | 0 | 100.00 | 100.00 | 29 | 0.25 / 2.14 / 6.54 | 274.92 / 278.77; 274.83 / 279.83 |
| messages | sse | target | 800 | 800 | 0 | 100.00 | 100.00 | 33 | 0.26 / 2.77 / 41.81 | 275.92 / 282.27; 275.90 / 305.35 |

- messages json, target process: 0.12 cores on average, 1275 us of CPU per request, RSS 31 MiB on average and 31 MiB at most.
- messages json, headers of the 800 good answers: 800 with a redaction, 800 with a domain, 800 with a card. A good answer has every original value and no marker, in the text and in the arguments of tools.
- messages json, requests that reached the upstream with raw personal values: 0.0 % (0 of 1000) through the target. Control, sent directly: 100.0 % (1000 of 1000).
- **Warning**, messages json, direct: the generator was late by 1.62 ms at p99. The tail of the latency is partly its own.
- **Warning**, messages json, target: the generator was late by 2.18 ms at p99. The tail of the latency is partly its own.
- messages sse, target process: 0.70 cores on average, 7500 us of CPU per request, RSS 32 MiB on average and 33 MiB at most.
- messages sse, headers of the 800 good answers: 800 with a redaction, 800 with a domain, 800 with a card. A good answer has every original value and no marker, in the text and in the arguments of tools.
- messages sse, requests that reached the upstream with raw personal values: 0.0 % (0 of 1000) through the target. Control, sent directly: 100.0 % (1000 of 1000).

## finops-privacy-corpus: topology-gateway

500 turns, seed 20261226, SHA-256 `ff28818745f4bee9aa39b6922e9bb052525839675011ee268724a7b449a5bdc9`, 50 requests per second, up to 256 in flight.

| Turns | Number | Expected | As expected | Outcomes | Tiers of the answers |
|---|---:|---|---:|---|---|
| trivial | 150 | answered | 150 | answered 150 | s 150 |
| code | 130 | answered | 130 | answered 130 | s 6, base 59, xl 30, xxl 35 |
| agentic | 100 | answered | 100 | answered 100 | base 18, xl 78, xxl 4 |
| agentic-loop | 25 | blocked: loop | 25 | blocked: loop 25 | - |
| personal-ids | 70 | answered | 70 | answered 70 | s 14, base 56 |
| art9 | 25 | blocked: art9 | 25 | blocked: art9 25 | - |

| Privacy and integrity, measured | Through the target | Control: direct |
|---|---|---|
| Turns with ids, IBANs, cards, addresses or keys that reached the upstream raw | 0.0 % (0 of 70) | 100.0 % (70 of 70) |
| Turns with special-category data (Art. 9) that reached the upstream | 0.0 % (0 of 25) | 100.0 % (25 of 25) |
| Answers with every original value back | 100.0 % (70 of 70) | |
| Tool calls whose arguments are a valid JSON object | 100.0 % (135 of 135) | |

| Cost of the 450 answered turns, modelled | USD | Saving of the gateway |
|---|---:|---:|
| gateway, tier by turn | 0.96435 | |
| everything on tier `xxl` (`tier-xxl`) | 2.64821 | 63.6 % |
| everything on tier `xl` (`tier-xl`) | 1.05928 | 9.0 % |
| everything on tier `base` (`tier-base`) | 0.21556 | none, it costs 4.5 times as much |
| everything on tier `s` (`tier-s`) | 0.04311 | none, it costs 22.4 times as much |

This is a model, not an invoice: tokens reported by the mock multiplied by the example prices of the configuration. It assumes that every tier writes answers of the same length and that a cheaper tier needs no second attempt; it says nothing about the quality of the answers. The fixed tiers are charged without the cards and prompts that the gateway adds. The 25 loops that were cut are not in the table: one more turn of each on the top tier would have cost 0.09980 USD.

Latency is not a result of this scenario, because every kind of turn has an answer of another length.

## Reproduce

`bench/run-local.sh` starts `mock-upstream` and `gateway serve --config bench/topology-config.yaml`, and then runs the following, each with
`--target`, `--baseline`, `--target-pid` and `--config`:

```
bench --scenario passthrough --rps 100 --duration 8s --warmup 2s --rounds 2
bench --scenario production-hotpath --rps 100 --duration 8s --warmup 2s --rounds 2
bench --scenario production-hotpath --api responses --rps 100 --duration 4s --warmup 1s --rounds 2
bench --scenario production-hotpath --api messages --rps 100 --duration 4s --warmup 1s --rounds 2
bench --scenario finops-privacy-corpus --rps 50
```

Prometheus counters of the gateway at the end, warm-up included: 12500 requests, 32242 redacted values, 20478 cards.
