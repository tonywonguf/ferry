# Design

## The request path

```
client -> net/http server -> path rule -> route -> JWT -> rate limit
       -> httputil.ReverseProxy (one for each pool)
            -> upstream.RoundTrip                      new layer
                 get a backend    <-- up or down, cost, free slot or line
                 one attempt      --> net/http.Transport --> backend
                 learn from it    --> failures, latency
                 try again?       <-- safe to repeat, budget has a token
```

One mutex for each pool protects the choice, the counters and the line. The
work under the mutex is less than 1 µs, and one core serves less than 20,000
requests per second.

## Decision 1: facts about the backend only

A proxy can blame a backend for a fault of the client. A review of the first
version of this plan found five such cases. These rules come from it:

- Failure of a backend: the dial fails, the connection breaks before the
  response header, or `response_timeout` ends. Everything else is not: a bad
  body, a client that goes away, a request that HTTP does not allow, one HTTP/2
  call that the backend resets. ferry looks at the type of the error (network
  error, end of file, timeout), so an unknown error is never a failure of the
  backend.
- Latency starts when the request is sent completely and ends at the
  response header. A slow upload does not make a backend slow.
- Slot: a request without a body takes a slot at the pick. A request with a
  body takes it when the body is sent completely. The slot is free again at the
  response header. Open streams, downloads and slow uploads hold no slot. When
  many uploads end at the same moment, the count can go above the limit.
- Open requests (for `least_requests` and `peak_ewma`) end when the handler
  ends, as today.

One small wrapper around the request body gives all of this: it sees the last
byte, it sees read errors of the client, and it keeps the body open when an
attempt fails before the first byte was read.

## Decision 2: what is safe to repeat

ferry repeats an attempt only when the backend cannot have acted on it, or when
a second run does no harm:

- The dial failed, and no byte of the body was read. Each method can go to
  another backend.
- The connection broke before the response header, and the request is GET,
  HEAD, OPTIONS or TRACE without a body and without `Upgrade`.

A failed dial does not prove that nothing was sent when the request has an
`Idempotency-Key`: net/http then sends it again on a new connection by itself. So
ferry does not repeat a POST with this header.

ferry never repeats a POST that was sent, an answer with a status code, or a
timeout (a slow query that runs three times makes an overload worse). A
request has at most 3 attempts, each on a different backend.

http.Transport also repeats some requests on the same backend when a reused
connection breaks. That stays, and the bound below counts only the attempts of
ferry.

Budget. Each pool has one counter. A request adds 0.2 tokens up to 100, and
a repeat takes 1. For R requests ferry makes at most 1.2 R + 100 attempts.
Finagle and Linkerd use the same 20 percent. The reserve must cover the
requests in flight on a backend that dies. By Little's law that number is
rate of one backend x latency: 5,000/3 x 2.6 ms = 4 in the test. The reserve is
too small when it is more than about 95, for example 1,700 requests per second
with 60 ms.

## Decision 3: one health state, two sources

Five failures in a row in the traffic mark a backend down at once. The active
check is the only way back (2 good checks, 2 to 4 s). So no client request is
used to find out if a backend works again, and there is no second state to
explain. HAProxy has the same rule (`observe layer4`, `on-error mark-down`).

If no backend of a pool is up, ferry uses all of them. A wrong health path or
a client that breaks connections on purpose can then not take out the pool.
Status codes do not count, because a 500 can be the fault of one request.

gRPC. `health_check` is `http` (default), `grpc` (the standard
`grpc.health.v1` call) or `tcp`.

Reload. A pool lives as long as its name is in the configuration. A reload
gives it a new list of backends and new settings. A backend with the same URL
keeps its state, and so does a rate limiter with the same route and rate. A pool
with another protocol, CA or timeout is a new pool: a request that waits in the
old line must not get a new backend with the old connections. The
checker of the pool keeps its rhythm, so many reloads cannot starve it. ferry
builds everything that can fail first, and then changes the pools.

## Decision 4: `peak_ewma`

cost = smoothed latency x (open requests + 1). The lowest cost wins, found by a
scan that starts at a rotating index.

- A sample above the average replaces it at once. A lower one pulls it down
  with weight exp(-dt / 10 s) (Finagle, Linkerd).
- The average also decays between samples, at the time of the pick. Without
  this a backend that was slow once never gets traffic again.
- An error (failure or 5xx) counts as at least twice the average of the backend
  and of the pool. Without this the backend that fails fastest looks best.
- An idle backend without a sample gets the next request. While that one is
  open, it counts with the mean of the others.

The real pool in virtual time (`TestStrategies`), 4 backends, 1,000 requests per
second, 60 s:

| Backend 3 | round_robin | least_requests | peak_ewma |
|---|---|---|---|
| 40 times slower, p99 | 319 ms | 88 ms | 12 ms |
| 500 in no time, errors | 25 % | 35 % | 0.03 % |
| slow until 20 s, its share after 45 s | 25 % | 25 % | 19 % |

Limits: gRPC errors in trailers are not seen. When routes with very different
costs share a pool, the strategy is no better than the others.

## Decision 5: `max_inflight` and a short line

A backend gets at most `max_inflight` requests at a time (`maxconn` in
HAProxy). The operator knows this number: the workers or database connections
of the backend. When all backends that are up are full, a request waits in one
line in ferry, first in first out:

- It waits at most 100 ms.
- If the line was never empty for 100 ms, a new request waits at most 5 ms.

This is the rule of Facebook's "Fail at Scale", a simple form of CoDel. A burst
gets time, and a permanent overload gets a fast 503 with `Retry-After: 1`. The
line in the backend stays short, so health checks still pass in an overload.

The real pool in virtual time (`TestOverload`), 2 backends, exponential service
times. Here "good" is an answer within 100 ms plus 4 service times:

| Workers, service time | `max_inflight` | Load / capacity | Good, % of capacity | Refused | p99 |
|---|---|---|---|---|---|
| 8, 5 ms | none | 2 | 0 | 0 % | 9,696 ms |
| 8, 5 ms | 12 | 0.7 | all requests | 0.0 % | 23 ms |
| 8, 5 ms | 12 | 0.9 | all requests | 0.1 % | 25 ms |
| 8, 5 ms | 8 | 2 | 101 | 49 % | 28 ms |
| 8, 5 ms | 12 | 2 | 101 | 50 % | 31 ms |
| 8, 5 ms | 24 | 2 | 101 | 49 % | 38 ms |
| 8, 5 ms | 12 | 3 | 100 | 67 % | 30 ms |
| 64, 50 ms | 96 | 3 | 101 | 66 % | 262 ms |

A value that is 3 times too large costs latency, not throughput.

Rejected: a limit that ferry finds itself. A simulation before the build showed a
bad case for each of three rules. Vegas refused 87 percent of a half load. A gradient
limiter lost half of the good answers at double load. A latency target refused
96 percent of a harmless load when the service time itself was above the
target. ferry cannot see the difference between "slow because of a line" and
"slow by nature". The operator can.

Without `max_inflight` nothing is refused, as today.

## Decision 6: the own HTTP/1.1 client is rejected

Milestone 4 has a client for GET without a body that skips the two goroutines
for each connection of http.Transport. It parses with net/http, so the risk of
wrong parsing is small, and it looks for unread bytes before it uses a
connection again. CPU for each HTTP/1.1 request:

| Build | laptop, slow clock (hpet), closed loop | desktop, normal clock (tsc) |
|---|---|---|
| published | 189 µs | about 120 µs |
| milestone 4 without the client | 137 µs | about 104 µs |
| milestone 4 with the client | 108 µs | about 91 µs |

The client reads the clock less often, and the clock of the laptop costs 1.2 µs
for each read. On a normal clock the client saves about 12 percent (the desktop
was not quiet, so this is a weak number). That does not pay for 440 lines that
own connections. The bugs in Traefik's fast proxy in 2026 were in exactly this
place. The branch stays in the development repo.

## Decision 7: the path rule

ferry never changes a path. It reads the path in three ways:

1. decoded, as the router does today
2. decoded, but `%2F` and `%5C` stay as they are
3. loose: `\` is `/`, parameters (`;x`) are removed from each segment, then
   empty segments are removed, and the case is ignored. The prefixes of the
   routes are compared in the same loose form.

ferry answers 400 if reading 3 has a `.` or `..` segment, or if the three
readings do not select the same route. `/files/a%2Fb` still works when one
route covers all readings. The prefix `/admin/` now also covers `/admin`. Two
prefixes that differ only in the loose form are a configuration error.

Not covered: a backend that decodes a path two times.

## Decision 8: cheaper requests

Each part was measured alone, one physical core, closed loop, median:

| Build | HTTP/1.1 (4 runs) | HTTP/2 with TLS (4 runs) | gRPC over h2c (2 to 4 runs) |
|---|---|---|---|
| published | 10,336/s | 7,358 | 7,139 |
| with decisions 1 to 5, no speed work | 9,883 | 6,808 | 6,419 |
| + pool for the copy buffers | 13,104 | 8,337 | 7,828 |
| + GC target of 400 percent | 13,779 | 8,781 | 8,280 |
| + no write timer for HTTP/2 | same | 9,039 | 8,693 |
| + build profile (PGO), rejected | 13,880 | 8,805 | 8,380 |
| published with `GOGC=400` | 13,084 | 8,707 | 9,017 |

The PGO line is the build of the GC line plus the profile, before the change of
the write timer. The last line is the important one: one environment variable
gives the published build the same speed, and gRPC is then faster than in the
new build. The new layer costs 4 to 12 percent (line 2 against line 1), and the speed work
pays that back with a gain. ferry sets the GC target itself, because an
operator does not know that a small heap makes the collector run all the time.
The price is memory: the heap can grow to five times what is in use. The
variable `GOGC` still wins.

`WriteByteTimeout` of net/http sets a timer for each write of HTTP/2. That was
5 percent of gRPC on the slow clock. The ping (30 s, answer within 15 s) already ends
a connection whose client does not read. A test showed this.

## Baseline

Ryzen 7 4800H, loopback, 64 connections, one physical core (2 threads) for the
proxy, median of 5 runs (raw lines in `bench/results/20261227-baseline`):

| | published ferry | nginx | HAProxy | Caddy |
|---|---|---|---|---|
| HTTP/1.1, most requests per second | 10,343 | 54,837 | 51,021 | 9,470 |
| HTTP/1.1 at 5,000/s, p50 / p99 | 230 / 1,528 µs | 183 / 374 | 215 / 464 | 290 / 2,801 |
| HTTP/1.1 at 10,000/s, p99 | 21 ms | 0.4 ms | 0.5 ms | 336 ms |
| HTTP/2 with TLS, most | 7,350 | 38,599 | 36,609 | 6,255 |
| gRPC over h2c, most | 7,162 | 14,489 | 19,852 | 5,229 |

A direct connection has a p50 of 53 µs, so the published ferry adds 0.18 ms.

## Targets

| Claim | Before | Target | Derivation |
|---|---|---|---|
| kill 1 of 3 backends, 5,000/s, GET | 8,307 of 60,065 fail | 0 | 4 in flight + 5 until down < 100 tokens |
| the same with POST | 8,300 fail | at most 20 | only the sent ones: 4 expected |
| 100 reloads, 1 of 2 backends down, 5,000/s | 47 % fail | 0 | the state survives |
| a backend that hangs (SIGSTOP), `least_requests` | new test | at most 50 late answers | its open requests stop the traffic |
| 1 of 4 backends 40 times slower | p99 101 ms | p99 under 15 ms | decision 4 |
| a backend that answers 500 at once | new test | under 0.1 % errors | decision 4 |
| 2 and 3 times the capacity, good answers | 0 | 95 % of capacity | decision 5, 24 slots |
| 0.7 times the capacity, refused | 0 | under 0.1 % | decision 5 |
| all backends reset | 1 attempt each | at most 1.2 R + 100 attempts | decision 2 |
| HTTP/1.1, most requests on one core | 10,300/s | 13,000/s | 137 µs measured without the client + 10 µs for the new layer |
| p50 at 5,000/s | 229 µs | not worse | 204 µs measured without the client |

"Good" means an answer 200 within 100 ms of the time when the request was due.
The backend of the overload test has exponential service times. Its capacity is
measured first, with a closed loop.

## Risks

- A wrong class of an error repeats a POST. Proof: a backend that counts
  request ids, a test over all kinds of errors, and mutation of the rule.
- The line loses a slot. Proof: a test with random cancels that ends with zero
  slots in use, under the race detector.
- The new layer costs speed. Proof: the suite also runs ferry with three
  backends and all new features on.
