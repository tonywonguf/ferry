# Stay up: failures, slow backends and overload

## Why

The measured baseline (public main 7371c25, one physical core, design.md)
shows that the speed of ferry is normal for a Go proxy, but ferry is fragile:

- One of three backends dies at 5,000 requests per second. 8,307 of 60,065
  requests get a 502 before the health check reacts.
- A reload while one of two backends is down erases the health state. 16,371
  of 35,032 requests get a 502.
- One of four backends is 40 times slower. The p99 is 101 ms with each
  strategy.
- The load is 1.5 times the capacity of the backends. No answer arrives
  within 100 ms, because the line in the backends grows without a limit.
- `/` is open and `/admin` needs a JWT. `/public/../admin`, `//admin` and
  `/x/..%2fadmin` get to the backend without a token.
- SIGTERM breaks the requests in flight.
- The health check marks each real gRPC backend down (it answers 415).

Speed is the weaker story. ferry serves 10,300 HTTP/1.1 requests per second on
one core, Caddy 9,500, and nginx and HAProxy more than 50,000. No change
inside net/http closes that gap.

## What changes

0. Defects: path rule, SIGTERM, 1xx answers, public metrics, `Upgrade`,
   compression, limits, gRPC health checks. Each gets a test that fails first.
1. A dead backend costs no request: ferry repeats a failed attempt on
   another backend when that is safe, inside a retry budget. Failures in
   traffic count like failed health checks. The state survives a reload.
2. A slow backend gets less traffic: a third strategy, `peak_ewma`.
3. Overload is refused early: `max_inflight` for each backend and a short
   line in ferry. A request that cannot start soon gets a 503 at once.
4. Cheaper requests: a pool of copy buffers, a GC target and fewer clock
   reads, from the old milestone 4 work.

## No redesign

net/http stays. It parses requests strictly and gets security fixes. One layer
moves. Today the handler picks a backend and then starts the reverse proxy, so
a failed attempt cannot go to another backend. The pick moves into the
RoundTripper of the reverse proxy. That is the only place that sees the
failure before the client gets a byte.

## Not in this change, with the reason

- Own HTTP/1.1 client (built and measured, not published): decision 6 in
  design.md.
- A limit that ferry finds itself (Vegas, gradient, latency target):
  decision 5. Each one refused most of a harmless load in one test.
- Hedged requests: they add load, and `peak_ewma` gives most of the gain.
- Prequal, power of two choices, subsetting, Maglev: they solve partial
  knowledge with many proxies or many backends. One ferry sees all of its
  requests, and a scan of 20 backends costs less than 1 µs.
- Own event loop, splice, HTTP/3, binary upgrade, shared rate limits.

## Impact

New optional fields: `strategy: peak_ewma`, `max_inflight`, `health_check`,
`connect_timeout` and `response_timeout` for a pool, `admin_listen` for the
server. Breaking: `/metrics` moves to `admin_listen`. If every backend is
marked down, ferry tries them all and does not answer 502 at once. Code:
`cmd/ferry`, `internal/balance`, `internal/router`, `internal/ratelimit`,
`internal/config`, new `internal/upstream`.
