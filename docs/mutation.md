# Mutation testing

A tool plants one small fault at a time and runs the tests. If no test fails,
the fault "survives". Then the code has a gap, or the fault changes nothing.

## Change "stay up", 2026-12-27

Scope: all Go code of ferry that changed since commit `7371c25` (retries, health,
`peak_ewma`, `max_inflight`, path rule, drain, speed). The tool runs the component
tests only.

```sh
gremlins unleash --diff 7371c25 --workers 2 --test-cpu 2 --timeout-coefficient 10 \
  -E '^e2e/' -E '_test\.go$' -E '^bench/' .
```

| Planted | Found | Survived | No component test | Run timed out | Score |
|---|---|---|---|---|---|
| 292 | 267 | 17 | 7 | 1 | 94.0 % |

If the 7 faults without a component test count as survivors, the score is 91.8 %.
They are in `main`, in `Hijack` and in the TCP check. The end-to-end tests run
this code as a separate process, and the tool does not see that.

The 17 survivors:

| Place | Fault | Result |
|---|---|---|
| handler.go, `up != "" && ...` (2 faults) | wrong `Upgrade` rule | found by the end-to-end tests |
| handler.go, `name[0] != 'X'` | headers like `X_Forwarded_For` pass | found by the end-to-end tests |
| handler.go, `!w.wrote \|\| code >= 200` | a 1xx answer counts as the final one | found by the end-to-end tests |
| handler.go, `b.Latency <= 0` | no latency on the metrics page | found by the end-to-end tests |
| upstream.go, `return 1` (early answer) | an unknown latency counts as 1 ns | a gap. `TestNoSampleForAnEarlyAnswer` now finds it |
| upstream.go, `return 1` (zero start) | the same for the other strategies | equivalent: they do not read the latency |
| handler.go, flush interval `1` | gRPC flush after 1 ns | equivalent for each client |
| handler.go, `code > 200` | a 200 is not saved | equivalent: 200 is the default |
| handler.go, `b.Latency >= 0` | a latency of 0 on the metrics page | not important |
| latency.go, `took <= 0` and `sample <= old` | the border of a comparison | equivalent: time is never exactly 0, and equal values give the same result |
| line.go, `> waitShort` | the border is 1 ns later | equivalent |
| probe.go, `>= 299` | status 299 is a failure | not important |
| main.go, transport.go (3 faults) | 10 s and 30 s | tuning values |

About 30 more faults were planted by hand and run against all tests, the
end-to-end tests too. Examples: a pool keeps its state after a change of the CA, SIGTERM does not
wait for the open requests, the copy buffers are not shared, an error counts
without the average of the pool. Two of them survived at first. One was a check
that did nothing, and it is removed. The other was a gap, and it has a test
now.

## Milestone 3, 2026-12-10

Date: 2026-12-10. The scope is the Go files that changed since milestone 2
(`git diff <milestone-2 commit>`), test files and `e2e/` excluded. Each run
used a scratch `HOME`, `GOCACHE` and `GOPATH` under `/tmp`, `nice -n 19`,
2 workers, and a 4 GB memory cap.

### 1. Operator mutants (gremlins)

Tool: gremlins (the `dev` build), command:

```sh
HOME=/tmp/ferry-mut-home GOCACHE=/tmp/ferry-mut-gocache GOPATH=/tmp/ferry-mut-home/go \
  nice -n 19 \
  gremlins unleash --diff <milestone-2 commit> --workers 2 --test-cpu 2 \
  -E '^e2e/' -E '_test\.go$' .
```

| Run | Killed | Lived | Not covered | Efficacy (killed / (killed+lived)) | Wall time |
|---|---|---|---|---|---|
| first | 111 | 18 | 20 | 86.05% | 1 min 8 s |
| after new tests | 117 | 12 | 20 | **90.70%** | 1 min 5 s |
| final (after the per-mode baseline change in `bench/cmd/report`) | 117 | 12 | 20 | **90.70%** | 1 min 28 s |

Gate: 80 percent or more. Passed. With the 20 not-covered mutants counted as
survivors, the score is 117 / 149 = 78.5%. Those 20 are all in `main`
functions (`cmd/ferry/main.go`, `bench/cmd/{backend,loadgen,tcprelay,report}`)
that only run as separate processes. The e2e tests and the benchmark run
them, but gremlins coverage does not see subprocesses.

Line coverage after the run (`go test -cover`): auth 100%, balance 98.9%,
config 96.6%, router 100%, xff 100%, metrics 100%, ratelimit 100%,
tlsconf 100%, cmd/ferry 79.5% (main.go runs only in e2e), bench/loadgen 97.9%,
bench/stats 100%, bench/cmd/report 82.2%.

### Survivors of the first run that got a test (gaps)

| Mutant | Behavior | New test |
|---|---|---|
| loadgen.go:123 `Timeout == 0` negated | an explicit request timeout was replaced | `TestRunTimeout` |
| loadgen.go:151 `/` to `*` (stagger) | open-loop workers started late, fewer requests | `TestRunOpenLoopRate` now needs 396 to 401 of 400 due requests |
| loadgen.go:158 `d > 0` negated | requests sent before their due time | `TestRunOpenLoopRate` asserts no negative latency |
| loadgen.go:248 `> 299` to `>= 299` | status 299 counted as an error | `TestRunStatus299` |
| loadgen.go:300 `>=` to `>` | percentile rank one past the end panics | `TestPercentile` case q=1.25 |
| config.go:132 `< 96` to `<= 96` | `::ffff:0.0.0.0/96` (all IPv4) rejected | `TestTrustedProxies` case |

### Remaining survivors (12), triaged

| Mutant | Group | Reason |
|---|---|---|
| loadgen.go:83 `90 * time.Second` to `/` | not important | idle connection timeout of the load generator, a tuning value; runs are 12 s with constant traffic |
| loadgen.go:107 `< 5` to `<= 5` | not important | per-worker error sample cap; `Run` caps the merged list at 5 again, so the result is the same |
| loadgen.go:124 `10 * time.Second` to `/` | not important | default request timeout, a tuning value |
| loadgen.go:149 `Rate > 0` to `>= 0` | equivalent | with rate 0 the computed start time is overwritten by the send time on the first request |
| loadgen.go:151:38 `*` to `/` | not important | all open-loop workers start at offset 0 instead of staggered; the count and the rate stay the same, only the phase of the first requests changes |
| loadgen.go:154 `Rate > 0` to `>= 0` | equivalent | in closed loop `due` is the previous send time, so the extra checks never stop or delay a worker |
| loadgen.go:158 `d > 0` to `d >= 0` | equivalent | a timer of 0 fires at once |
| loadgen.go:190 `Rate > 0` to `>= 0` | equivalent | adds an interval of 0 to a value that is overwritten next iteration |
| loadgen.go:201 `>` to `>=` | equivalent | on equality the assignment writes the same value |
| loadgen.go:297 `< 0` to `<= 0` | equivalent | sets 0 to 0 |
| handler.go:124 FlushInterval `-1` to `1` | not important | a 1 ns flush interval also flushes each gRPC message at once; the streaming test cannot tell them apart, and no client can |
| handler.go:152 `len(prior) > 0` to `>= 0` | equivalent | with no incoming header the copy is nil, and SetXForwarded then writes only the peer address |

No gap survivor is left.

### 2. Hand-written mutants (domain risks)

Each mutant is a find-and-replace on one source file. A small runner applies
one mutant at a time and runs `go test -count=1 ./...` (component and e2e
tests, about 11 s per mutant). The mutants are in
[domain-mutants.jsonl](domain-mutants.jsonl).

Score: 13 of 14 killed (92.9%).

| ID | Planted fault | Result |
|---|---|---|
| c1 | prefix match ignores segment boundaries | killed |
| c2 | require_exp check removed | killed |
| c3 | require_exp defaults to false | killed |
| c4 | unset require_exp means false in the handler | killed |
| c5 | client X-Forwarded-For forwarded from any peer | killed |
| c6 | client IP is the leftmost (spoofable) XFF entry | killed |
| c7 | rate-limit key trusts XFF from everyone | killed |
| c8 | round-robin pick race put back | killed |
| c9 | Retry-After floor `secs < 1` to `secs < 0` | survived: equivalent |
| c10 | the down log loses the probe error | killed |
| c11 | `ferry_backend_up` inverted | killed |
| c12 | trusted_proxies parsed but dropped | killed |
| c13 | handler ignores trusted_proxies for the limit key | killed |
| c14 | require_exp on a non-jwt route accepted | killed |

c9 is equivalent: the limiter only refuses when a token is missing, and then
it returns a wait of at least 1 ns, so `ceil(wait.Seconds())` is already at
least 1. The floor is a guard that never triggers.

### Summary

```
Mutation run: gremlins dev, scope: Go files changed since milestone 2, 1 min per run
Score: 86.05% -> 90.70% (killed/covered), hand-written mutants 92.9% (13/14)
Survivors: 7 equivalent (+1 hand-written mutant), 5 not important, 0 gap
```
