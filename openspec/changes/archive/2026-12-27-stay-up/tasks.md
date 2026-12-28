Each numbered group was one or more pull requests. Each had component tests,
end-to-end tests on the real binary, the race detector, and a mutation run on the
changed files (see docs/mutation.md).

## 1. Benchmark
- [x] 1.1 Open-loop generator, suite with nginx, HAProxy and Caddy, fault scenarios
- [x] 1.2 Scenarios hang (SIGSTOP), fast 500 and outage, and exponential service time. Recovery is a test in virtual time. Direct HTTP/2 is dropped, because nginx at 38,600 requests per second shows that the generator is fast enough
- [x] 1.3 Baseline: 5 runs, raw results

## 2. Defects (the test fails first)
- [x] 2.1 Path rule, with a fuzz test
- [x] 2.2 `admin_listen`. Metrics leave the public listener
- [x] 2.3 Rate-limit keys, header and stream limits
- [x] 2.4 1xx answers, `Upgrade`, compression
- [x] 2.5 SIGTERM waits for requests in flight and WebSockets
- [x] 2.6 gRPC and TCP health checks

## 3. A dead backend costs no request
- [x] 3.1 `internal/upstream`: attempts, safe repeat, budget, timeouts
- [x] 3.2 Failures in traffic mark a backend down. All down means all used
- [x] 3.3 Pools live over a reload
- [x] 3.4 Scenarios kill, killpost, hang, reload, outage

## 4. Slow backends
- [x] 4.1 `peak_ewma`, scenarios slow and fast 500, recovery in virtual time

## 5. Overload
- [x] 5.1 `max_inflight` and the line, `TestOverload` on the real code in place of bench/sim, scenario overload

## 6. Speed
- [x] 6.1 Buffer pool, GC target, no write timer. One run without each part, and the published build with the same GC target

## 7. Numbers
- [x] 7.1 Old proofs at a higher load, README with diagram, limits and feature map, archive of this change
- [ ] 7.2 Final runs, and their tables in the README
