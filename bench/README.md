# Benchmark

What does the gateway add to a call, does it do its work under load, and what do its decisions save? These programs measure that, and only
that: they say nothing about the quality of the answers of any model.

```sh
bench/run-local.sh        # this gateway alone, five minutes, no Docker: writes bench/RESULTS_LOCAL.md
bench/run-vs-litellm.sh   # this gateway and LiteLLM, Linux with Docker: writes bench/RESULTS_VS_LITELLM.md
```

| Part | What it is |
|---|---|
| `cmd/bench` | open-loop load generator and reports (Markdown, JSON, CSV) |
| `cmd/mock-upstream` | deterministic model provider with a fixed latency, which also counts the personal data that reaches it |
| `internal/corpus` | the texts: 500 fixed turns and the prompts of the load scenarios |
| `topology-config.yaml`, `litellm-config.yaml`, `docker-compose.bench.yml` | the two proxies under test |

## Method

**Open loop.** The timetable is computed before the first request and nothing changes it. The clock of a request starts when it was *due*, not
when it was sent. A generator that waits for answers before it sends the next request sends fewer requests exactly when the target is slow,
and hides the queue: this mistake is called coordinated omission.

**Overload is counted, not smoothed.** At most `--concurrency` requests are in flight. What is due when every slot is taken is *dropped* and
reported. As soon as one request is dropped or fails, the percentiles look better than the truth, and the report prints a warning.

**Exact percentiles.** All samples are kept, and a percentile is one of them (nearest rank). Rounds are joined before the percentiles are
taken, and shown one by one, so that you see how much they differ. Be careful with p99: with 1600 samples it rests on the 16 slowest.

**A direct baseline.** Every mode runs directly against the mock and through the target, with the same timetable and the same bodies, in the
order direct, target, target, direct. A machine that gets slower meanwhile does not count against one of them. The report subtracts
percentile from percentile. **That is not the percentile of the added time**: the slowest request of one run is not the slowest of the other.
The difference at p50 is a good estimate of the usual overhead; at p99 and max it is only an indication.

**The generator is measured too.** Its lag is the time between the moment a request was due and the moment it was sent. It is part of the
latency. When it is as large as the difference that you want to see, the report warns: use a larger machine or a lower rate.

**Every answer is checked**: complete, meant for this request, all original values back, no marker left, and valid JSON in the arguments of
tool calls. Anything else is an error and not a fast answer.

**Leaks are counted where they would arrive.** The mock searches each body, raw and decoded, for every personal value of the corpus.
`DELETE /stats` resets the counters, `GET /stats` shows them. The direct runs are the control: there it must find everything, and it does.

CPU and memory come from `/proc`, for the process and its children, during the measured time only.

## Scenarios

| `--scenario` | What it sends | What to look at |
|---|---|---|
| `passthrough` | plain questions, JSON and SSE | what the gateway adds. **Its whole pipeline is on here too**; there is just nothing to redact |
| `production-hotpath` | billing questions with a Spanish id, an IBAN, an e-mail address and a card each; one in four asks for a tool call | the same with redaction, rehydration across chunks, the Art. 9 check, domains, cards and metrics at work. The headers of the answers prove that they were |
| `finops-privacy-corpus` | the 500 turns, once directly and once through the gateway | blocks, leaks, rehydration, tool calls and modelled cost. Not the latency |

`--api chat|responses|messages` selects the API of the first two.

The corpus has 150 trivial turns, 130 about code, 100 steps of coding agents, 25 agents that repeat the same failing call, 70 with personal
values and 25 with special-category data. Every id, IBAN and card is made up, with valid check digits. It comes from a seed, and a test pins its
SHA-256, which every report shows: results with another hash cannot be compared. The turns were written by the authors of the gateway, in
Spanish and English. **They show that it does what it claims on these texts, not how it does on yours.** When the gateway misses one, the
result says so, and the corpus is not changed to hide it.

The first run did miss some: 2 of the 25 special-category turns went out, because the lexicon knew a "member of a union" and not a "member of a
trade union". The lexicon has those phrases since then. Read the figure for that kind of turn accordingly: it now shows that a known gap is
closed, not that there are no others.

**The savings are a model, not an invoice.** Tokens reported by the mock, multiplied by the example prices in `topology-config.yaml`, for the
tier that the gateway chose and for every turn on one fixed tier. It assumes answers of the same length on every tier and no second attempt
after a poor answer of a cheap one. The share of trivial turns decides the outcome, and that share is ours. Use your own prices and traffic.

## The mock upstream

An answer takes `--ttft` plus `--inter-token` for each further token, counted from the arrival of the request, as JSON or as a stream. The work of
the mock itself happens within that time. It repeats the last text of the user (`--echo`) in pieces of `--chunk-bytes`, so that markers arrive
split, and then writes words that never repeat, because a gateway may cut an answer that does. Usage counts four characters as one token.

## Against LiteLLM

`run-vs-litellm.sh` starts one proxy at a time, in the order topology, litellm, litellm, topology, each with the same CPU and memory limits
(`CPUS=2`, `MEMORY=4g`), against the same mock. The image is the official one, pinned by digest. **No figure of LiteLLM is published in this
repository unless this script measured it.** Know what the comparison is and is not:

- Only `passthrough` is compared. LiteLLM is configured to do nothing but forward: no keys, no database, no callbacks, no retries. That is its best
  case. The gateway runs its privacy pipeline all the time; that is not switched off to look better.
- The other scenarios are left out because LiteLLM needs further services for personal data, and a proxy without them would fail by
  configuration and not by merit.
- LiteLLM runs one worker for each CPU (`LITELLM_WORKERS`). Memory is the sum over its processes and counts shared pages in each.
- LiteLLM has many features that this gateway does not have. A few milliseconds are rarely the reason to choose one of them:
  see [Running next to LiteLLM](../docs/litellm-coexistence.md).

## Limits

- One machine and loopback: no network, no TLS, no other tenants. The generator, the target and the mock share the CPUs.
- One rate at a time. The figures are those of a gateway that is far from saturated; to find its limit, raise `--rps` until requests are
  dropped or the lag warning appears.
- The router works in `lexical` mode. With vectors, a new text costs one more call to the embeddings backend.
- An exact copy of a value is a leak; the detector of the mock does not notice half of one, or one in another notation.

## Your own target

```sh
go build -o bin/ ./bench/cmd/...
bin/mock-upstream --ttft 20ms --inter-token 2ms &
export KEY=...   # never as a flag: the process list shows flags
bin/bench --scenario passthrough --target http://127.0.0.1:8080 --baseline http://127.0.0.1:18181 --api-key-env KEY \
  --rps 100 --duration 30s --target-pid "$(pgrep -x gateway)" --json out.json --csv out.csv
```

The target must forward to the mock, or the difference to the baseline means nothing. `--model` sets the model name of the requests.
`--target-container` finds the process of a local Docker container.
