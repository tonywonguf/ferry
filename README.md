# ferry

ferry is a small L7 edge proxy for HTTP and gRPC, written in Go with only the
standard library. It terminates TLS (and mTLS), routes by host and path prefix
to pools of backends, checks backend health, verifies JWTs, limits request
rates, exports Prometheus metrics, and reloads its config on SIGHUP without
dropping requests.

The goal of the project is a proxy whose behavior and overhead are measured,
not claimed. Every number in this file comes from a test or from a script in
`bench/`.

## Features

- **Routing**: host (exact, case-insensitive, port ignored) plus path prefix.
  Prefixes match on segment boundaries: `/api` matches `/api` and `/api/x`,
  not `/apix`. The longest prefix wins. On a tie an exact host beats a
  wildcard route, then the first declared route wins.
- **Load balancing** per pool: `round_robin`, `least_requests` or `peak_ewma`.
  The last one multiplies the open requests with an average of the latency that
  rises at once and falls slowly. An error counts as a slow answer. Use it when
  the requests of a pool cost about the same.
- **Active health checks**: `GET <path>`, the standard gRPC health call or a
  TCP connection (`health_check`), per backend at an interval. A backend
  is marked down after `down_after` failures and up after `up_after`
  successes. State changes are logged and exported as `ferry_backend_up`.
- **Safe retries**: when a connection to a backend fails, ferry sends the
  request to another backend, at most 3 in total. It does so for any method
  when nothing was sent, and for GET, HEAD, OPTIONS and TRACE without a body
  when no response header arrived. It never repeats a POST that was sent, an
  answer with a status code, or a timeout. A budget keeps the repeats of a
  pool under 20 percent of its requests plus 100, so a broken pool cannot
  cause a retry storm.
- **Failures in the traffic** mark a backend down after 5 in a row, before the
  health check sees the problem. Only good health checks mark it up again. If
  no backend is up, ferry uses all of them. Errors of the client do not count.
- **Overload protection**: with `max_inflight` a backend works on at most that
  many requests at a time. When all are full, a request waits in one line in
  ferry: 100 ms at most, or 5 ms when the line was not empty for 100 ms. Then
  it gets a 503 with `Retry-After: 1`. Streams, downloads and slow uploads take
  no slot.
- **Timeouts**: `connect_timeout` for a new connection and `response_timeout`
  from the end of the request to the response header (504).
- **JWT auth (HS256)**: `Authorization: Bearer <token>`. The alg must be
  `HS256`, the signature check is constant time, `exp` and `nbf` have 5 s
  leeway. `exp` is required by default (`require_exp`, default `true`).
- **Rate limiting**: token bucket per route and key. The key is the verified
  client certificate subject, else the JWT subject, else the client IP.
  Refusals get `429` with `Retry-After` in whole seconds.
- **X-Forwarded-For**: ignored and replaced unless the direct peer is in
  `trusted_proxies` (default: none). For a trusted peer the incoming chain is
  kept, the peer is appended, and the client IP for rate limiting is the
  rightmost address that is not a trusted proxy.
- **TLS and mTLS** on the listener (TLS 1.2 or newer, ALPN `h2` and
  `http/1.1`). `client_ca_file` makes a verified client certificate mandatory.
- **HTTP/2**: over TLS, and h2c (prior knowledge) on a plain listener.
  Backends can be HTTP/1.1, h2c, or h2 over TLS.
- **gRPC pass-through**: `application/grpc*` requests are streamed without
  buffering (flush on every write), and trailers pass through.
- **Bounded clients**: 64 KiB of headers, 100 HTTP/2 streams for each
  connection, and one rate-limit bucket for each IPv4 address or IPv6 /64.
  A limiter keeps at most 200,000 buckets.
- **Transparent**: the path and the query pass as the client wrote them, 1xx
  answers pass, ferry never adds or removes a compression, and only
  `Upgrade: websocket` opens a tunnel.
- **Hot reload**: SIGHUP re-reads the file. A valid file swaps the routes
  atomically. Health, connections and rate-limit buckets stay when their
  settings did not change. An invalid file is logged and the old config keeps
  serving.
- **Clean stop**: after SIGTERM or SIGINT ferry takes no new connection and
  waits up to 10 seconds for the open requests and WebSockets. The exit code
  is 0 when all of them finished.
- **One reading of a path**: ferry never changes a path. It answers 400 when a
  path has a dot segment or a control character, or when a backend can read
  it as the path of another route: `//admin`, `/x/..%2fadmin`, `/admin;x`,
  `/ADMIN`. So the JWT and rate limit of a route cover each path that the
  backend serves for it. `X-Original-URL` and `X-Rewrite-URL` do not pass,
  and neither do headers like `X_Forwarded_For`, which some backends read as
  `X-Forwarded-For`.
- **Metrics**: `GET /metrics` on `admin_listen` in the Prometheus text format: request counts
  by route and code, a latency histogram per route, backend health.

## Design

```mermaid
flowchart LR
  C[client] --> S["net/http server<br>TLS, HTTP/1.1, HTTP/2"]
  S --> P["path rule<br>and route"] --> A[JWT] --> L[rate limit] --> R["httputil.<br>ReverseProxy"]
  R --> U["upstream.Transport<br>pick, try, learn, repeat"]
  U <--> B[("balance.Pool<br>health, latency,<br>slots and line, budget")]
  U --> T["net/http Transport<br>connections"] --> W[backends]
  H[health checks] --> B
```

Go's net/http parses and writes all HTTP. ferry adds the decisions: which
backend gets a request, when to try another one, and when to refuse.

- **One place for failures.** `internal/upstream` is an `http.RoundTripper`. It
  is the only place that sees a failed attempt before the client gets a byte.
- **One mutex for each pool.** `internal/balance` keeps all state of a pool. The
  work under the mutex is less than 1 µs.
- **A backend is blamed only for its own faults.** A client that sends a bad
  body, uploads slowly or goes away changes no health, no latency and no slot.
- **A pool lives longer than a configuration.** A reload changes the settings
  of a pool, not its state.

Rejected, with numbers in [the design document](openspec/changes/archive/2026-12-27-stay-up/design.md):
an own HTTP/1.1 client (12 percent less CPU on a normal clock, for 440 lines
that own connections), a limit that ferry finds itself, and hedged requests.

| Capability | Spec | Code | Tests |
|---|---|---|---|
| One reading of a path | [request-routing](openspec/specs/request-routing/spec.md) | `internal/router` | `FuzzMatch`, `TestOnePath` |
| Retries, budget, health, reload | [failure-handling](openspec/specs/failure-handling/spec.md) | `internal/upstream`, `internal/balance` | `TestRepeatRule`, `TestWhoIsToBlame`, `TestKillLosesNoGET`, `TestPOSTIsSentOnce`, `TestNoRetryStorm`, `TestReloadKeepsHealth` |
| `peak_ewma` | [load-balancing](openspec/specs/load-balancing/spec.md) | `internal/balance/latency.go` | `TestStrategies`, `TestPeakEWMA` |
| `max_inflight` | [overload-control](openspec/specs/overload-control/spec.md) | `internal/balance/line.go`, `lease.go` | `TestOverload`, `TestLine`, `TestOverloadIsRefusedEarly`, `TestSlowUploadsHoldNoSlot` |
| Stop without a cut request | [lifecycle](openspec/specs/lifecycle/spec.md) | `cmd/ferry/main.go` | `TestSIGTERM...` |
| Numbers | [benchmark](openspec/specs/benchmark/spec.md) | `bench/` | `bench/openloop`, `bench/cmd/table` |

## Config example

```json
{
  "listen": ":8443",
  "admin_listen": "127.0.0.1:9100",
  "tls": {"cert_file": "server.pem", "key_file": "server.key", "client_ca_file": "clients-ca.pem"},
  "trusted_proxies": ["10.0.0.0/8"],
  "health": {"interval": "2s", "timeout": "1s", "path": "/healthz", "down_after": 3, "up_after": 2},
  "pools": {
    "api":  {"strategy": "least_requests", "backends": ["http://10.1.0.1:9000", "http://10.1.0.2:9000"]},
    "grpc": {"protocol": "h2c", "health_check": "grpc", "backends": ["http://10.1.0.3:9090"]}
  },
  "routes": [
    {"name": "api", "host": "api.example.com", "path_prefix": "/v1", "pool": "api",
     "auth": {"type": "jwt", "secret_env": "FERRY_JWT_SECRET"},
     "rate_limit": {"rate": 50, "burst": 100}},
    {"name": "grpc", "path_prefix": "/pkg.Echo", "pool": "grpc"}
  ]
}
```

| Field | Meaning |
|---|---|
| `listen` | listen address (required) |
| `admin_listen` | address for `/metrics`. The page names the backends, so keep it private (default: no metrics page) |
| `tls` | `cert_file`, `key_file`. `client_ca_file` turns on mTLS |
| `h2c` | serve HTTP/2 without TLS next to HTTP/1.1 (not with `tls`) |
| `trusted_proxies` | IPs or CIDR ranges whose `X-Forwarded-For` is believed (default none) |
| `health` | `interval` (2s), `timeout` (1s), `path` (`/`), `down_after` (3), `up_after` (2) |
| `pools.<name>` | `backends` (http or https URLs), `strategy` (`round_robin`, `least_requests`, `peak_ewma`), `protocol` (`http1`, `h2c`, `h2`), `health_check` (`http`, `grpc` for `grpc.health.v1`, `tcp`), `max_inflight` (no limit), `connect_timeout` (1s), `response_timeout` (30s for `http1`, none for `h2c` and `h2`), `tls_ca_file`, `tls_server_name` |
| `routes[]` | `name`, `host` (empty = any), `path_prefix` (`/v1` and `/v1/` are the same), `pool`, `rate_limit` (`rate` per second, `burst`), `auth` (`type` `none` or `jwt`, `secret_env`, `require_exp`) |

The JWT secret is read from the environment variable named in `secret_env`,
never from the file. Unknown fields are an error.

## Run

```sh
go build -o ferry ./cmd/ferry
FERRY_JWT_SECRET=... ./ferry -config ferry.json
kill -HUP "$(pidof ferry)"     # reload the config
```

## Test layers

```sh
go test -race -count=1 ./...   # the first three layers below
```

1. **Component tests** (`internal/...`, `cmd/ferry`, `bench/...`): tables for
   the router, the path rule, JWT, configuration, token bucket, choice of a
   backend, retry rule, budget, metrics and TLS. `FuzzMatch` makes sure that no
   path gets around a protected route.
2. **Tests in virtual time** (`internal/balance`, `internal/upstream`, with
   `testing/synctest`): the
   real pool with slow, failing and overloaded backends. One minute of traffic
   takes less than one second, and no other program can disturb the result.
3. **End-to-end tests** (`e2e/`): they build the real `ferry` binary, start it
   with real backends as processes, and send real traffic:

   | Test | What it proves |
   |---|---|
   | `TestKillLosesNoGET` | 1 of 3 backends gets SIGKILL under load. No GET fails |
   | `TestPOSTIsSentOnce` | each POST gets to one backend, one time |
   | `TestNoRetryStorm` | all backends break. The attempts stay within the budget |
   | `TestSIGHUPReloadUnderLoad` | 25 reloads under load. No request fails |
   | `TestReloadKeepsHealth` | a reload does not forget that a backend is down |
   | `TestBadClientsMarkNothingDown` | faults of clients do not mark a backend down |
   | `TestDeadBackendEndsAnOpenStream` | a gRPC client gets an error when the backend of its stream dies |
   | `TestPeakEWMA` | a slow backend gets little traffic |
   | `TestOverloadIsRefusedEarly` | an overload gets 503 fast, and the rest stays fast |
   | `TestSlowUploadsHoldNoSlot` | slow clients cannot use the slots |
   | `TestSIGTERM...` | open requests and WebSockets end before the exit |
   | `TestOnePath`, `TestJWT401`, `TestMTLS` | router, JWT, rate limit and backend see the same path. Bad tokens and certificates do not pass |
   | `TestEarlyHints`, `TestQueryIsUntouched`, `TestEncodingIsUntouched` | ferry changes nothing that it must not change |

4. **Mutation testing**: a tool plants faults in the code, and the tests must
   find them. The score and each fault that the tests did not find are in
   [docs/mutation.md](docs/mutation.md).

## Benchmark

This section describes the version before the change "stay up" (commit `7371c25`),
with two physical cores. The baseline of that change is in
[`bench/results/20261227-baseline`](bench/results/20261227-baseline/report.md), next to nginx, HAProxy and
Caddy. `bench/final.sh` measures the old and the new version. Its tables follow here.

Source: [`bench/results/20261210T160241Z/`](bench/results/20261210T160241Z/) (raw JSON lines per run, `load.log`, `machine.txt`,
`report.md`). Reproduce with `HOST=<ssh host> bench/run.sh` (default `RUNS=5`).

**Method.** One machine, loopback only: AMD Ryzen 7 4800H (8 cores, 16
threads), 15 GB RAM, Linux 6.12.118 (Debian 13), governor schedutil, static Go
binaries (`CGO_ENABLED=0`). `taskset` pins the backend to CPUs 2-5, the proxy
under test to CPUs 6-9 (two physical cores), and the load generator to CPUs
10-15; core 0 is left to the OS. The backend (`bench/cmd/backend`) answers a
GET with an 18-byte body, and a gRPC-shaped POST (5-byte framed message,
`grpc-status` trailer) with an echo. The load generator (`bench/cmd/loadgen`)
records every latency:

- *closed loop*, 32 workers: each worker sends the next request when the last
  one ends. This finds the throughput ceiling; latency there is mostly
  queueing (Little's law: 32 / RPS).
- *open loop*, 5,000 requests per second over 64 workers: requests are due
  on a fixed schedule and latency counts from the due time, so stalls are not
  hidden (no coordinated omission).

Each run is 2 s warmup plus 10 s measured. Each of the 12 scenarios ran 5
times, interleaved (all scenarios of run 1, then run 2, ...). Before each run
the script waited until other processes used at most 5% of all CPU time; no
run had to start on a busy machine. HTTP/1.1 uses keep-alive (one connection
per worker); h2c uses one shared HTTP/2 connection, as a gRPC client does.
The JWT scenario signs one HS256 token and sets the rate limit high (10
million per second) so the limiter runs but never refuses.

Values are mean ± the half width of the 95% confidence interval (Student t,
n = 5) over the runs. "Added" is the difference of the means to the `direct`
run of the same mode. No run had an error; each run has at least 50,000
requests.

| scenario | mode | runs | RPS | p50 µs | p99 µs | p99.9 µs | added p50 µs | added p99 µs | errors |
|---|---|---|---|---|---|---|---|---|---|
| direct | http1, closed loop c=32 | 5 | 66509 ± 1427 | 356 ± 10 | 1972 ± 79 | 3766 | baseline | baseline | 0 |
| direct@5000rps | http1, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 328 ± 8 | 1329 ± 41 | 1595 | baseline | baseline | 0 |
| tcp-relay | http1, closed loop c=32 | 5 | 63187 ± 2068 | 410 ± 21 | 1796 ± 36 | 3898 | +54 (vs direct) | -176 | 0 |
| tcp-relay@5000rps | http1, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 421 ± 37 | 1575 ± 1298 | 2700 | +94 (vs direct@5000rps) | +246 | 0 |
| ferry | http1, closed loop c=32 | 5 | 17206 ± 1007 | 1717 ± 103 | 5420 ± 369 | 7294 | +1362 (vs direct) | +3448 | 0 |
| ferry@5000rps | http1, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 494 ± 51 | 1192 ± 180 | 2230 | +166 (vs direct@5000rps) | -137 | 0 |
| ferry-jwt-rl | http1, closed loop c=32 | 5 | 15442 ± 581 | 1927 ± 67 | 5937 ± 315 | 8027 | +1572 (vs direct) | +3965 | 0 |
| ferry-jwt-rl@5000rps | http1, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 510 ± 48 | 1282 ± 183 | 2363 | +182 (vs direct@5000rps) | -47 | 0 |
| direct-h2c-grpc | h2c grpc, closed loop c=32 | 5 | 19956 ± 1023 | 1595 ± 81 | 2794 ± 206 | 3321 | baseline | baseline | 0 |
| direct-h2c-grpc@5000rps | h2c grpc, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 378 ± 60 | 1207 ± 243 | 1853 | baseline | baseline | 0 |
| ferry-h2c-grpc | h2c grpc, closed loop c=32 | 5 | 9927 ± 193 | 3227 ± 57 | 6143 ± 43 | 8221 | +1632 (vs direct-h2c-grpc) | +3349 | 0 |
| ferry-h2c-grpc@5000rps | h2c grpc, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 781 ± 12 | 2227 ± 46 | 4090 | +403 (vs direct-h2c-grpc@5000rps) | +1020 | 0 |

**What the numbers say.**

- At 5,000 RPS (open loop), ferry adds about **0.17 ms at p50** over a direct
  connection (494 vs 328 µs). The p99 difference is inside the noise
  (1,192 ± 180 vs 1,329 ± 41 µs). JWT verification plus the rate limiter add
  about 16 µs more at p50 (510 vs 494 µs, inside the intervals). The project's
  target (p99 added latency under 1 ms at 5k RPS) holds here, but on two
  physical cores, not one.
- The raw TCP relay adds about 0.09 ms at p50 at 5,000 RPS, so roughly half
  of ferry's added p50 is the extra hop itself and half is HTTP parsing,
  routing and the second request.
- Throughput ceiling: on two cores ferry serves about **17,200 RPS** over
  HTTP/1.1 (15,400 with JWT and rate limit), against 63,200 for the raw
  relay and 66,500 direct. An HTTP-aware proxy costs much more CPU per
  request than a byte copier; this run does not split where that time goes
  (no profile yet).
- gRPC over h2c: at 5,000 RPS ferry
  adds 0.40 ms at p50 and 1.0 ms at p99 over direct h2c (781 vs 378 µs,
  2,227 vs 1,207 µs), more than for HTTP/1.1. At the ceiling ferry halves
  the gRPC-shaped throughput (9,900 vs 20,000 RPS). A single HTTP/2
  connection on each side puts every stream through one connection's
  read/write loops, which is the likely reason; it is not measured
  separately.

## Limits

What ferry does not do:

- A POST that was sent on a connection that breaks gets a 502. ferry cannot
  know if the backend did the work. "No request is lost" is true for GET, HEAD,
  OPTIONS and TRACE without a body only.
- It does not repeat an answer with a status code, for example a 503 of a
  backend. It does not send hedged requests.
- `max_inflight` is a number that the operator must know. Without it an overload
  goes to the backends.
- `peak_ewma` sees HTTP status codes, not gRPC errors in trailers. It is no
  help when cheap and expensive requests share a pool.
- If a header of a client makes an h2c backend close its connection, that counts
  as a failure of the backend. Five in a row mark it down until the health check
  passes. If no backend is up, ferry uses all of them.
- A backend that decodes a path two times can still read another path.
- JWT: HS256 only. There is no RS256, ES256 or JWKS, and no `aud` or `iss` rule.
- Each process counts its own rate limits, slots and retry budget. Two ferry
  processes allow two times the limit.
- `X-Forwarded-Host` and `X-Forwarded-Proto` always describe the request that
  ferry received. Only `X-Forwarded-For` uses `trusted_proxies`. There is no
  `Forwarded` header (RFC 7239).
- A reload cannot change `listen`, `admin_listen` or `h2c`, and it cannot turn
  TLS or mTLS on or off. That needs a restart.
- There is no limit for the size of a body, no timeout for one route, and no
  access log.
- The benchmark ran on one laptop over loopback. It says nothing about real
  networks, and more cores were not tested.
