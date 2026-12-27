Each numbered group is one pull request. Each has component tests, end-to-end
tests on the real binary, the race detector, and a mutation run on the changed
files (80 percent, or an explanation for each survivor).

## 1. Benchmark
- [x] 1.1 Open-loop generator, suite with nginx, HAProxy and Caddy, fault scenarios
- [ ] 1.2 Scenarios hang (SIGSTOP), fast 500, recovery and outage; exponential service time; direct HTTP/2
- [ ] 1.3 Baseline: 5 runs, raw results

## 2. Defects (the test fails first)
- [ ] 2.1 Path rule, with a fuzz test
- [ ] 2.2 `admin_listen`; metrics leave the public listener
- [ ] 2.3 Rate-limit keys; header and stream limits
- [ ] 2.4 1xx answers; `Upgrade`; compression
- [ ] 2.5 SIGTERM waits for requests in flight and WebSockets
- [ ] 2.6 gRPC and TCP health checks

## 3. A dead backend costs no request
- [ ] 3.1 `internal/upstream`: attempts, safe repeat, budget, timeouts
- [ ] 3.2 Failures in traffic mark a backend down; all down means all used
- [ ] 3.3 Pools live over a reload
- [ ] 3.4 Scenarios kill, killpost, hang, reload, outage

## 4. Slow backends
- [ ] 4.1 `peak_ewma`; scenarios slow, fast 500, recovery

## 5. Overload
- [ ] 5.1 `max_inflight` and the line; bench/sim as a test of the real code; scenario overload

## 6. Speed
- [ ] 6.1 Buffer pool, GC target, clock reads; one run without each part, and the published build with the same GC target

## 7. Numbers
- [ ] 7.1 Old proofs at a higher load; final runs; README with diagram, limits and feature map; archive this change
