# failure-handling Specification

## Purpose

A backend that dies, hangs or breaks connections costs the clients as few requests as possible. ferry never does work two times that is not safe to do two times.

## Requirements

### Requirement: Safe repeat
ferry SHALL repeat a failed attempt on a backend that the request did not try before, when the dial failed and no byte of the body was read, or when the connection broke before the response header of a GET, HEAD, OPTIONS or TRACE without a body and without `Upgrade`. ferry SHALL NOT repeat other requests. A request SHALL have at most 3 attempts.

#### Scenario: A backend dies under load
- **WHEN** one of three backends gets SIGKILL at 5,000 GET requests per second
- **THEN** no client gets an error

#### Scenario: POST that was sent
- **WHEN** the connection breaks after ferry sent a POST
- **THEN** the client gets 502 and no backend gets the request two times

#### Scenario: POST with an Idempotency-Key
- **WHEN** such a POST fails, and the last error is a failed dial
- **THEN** ferry does not send it to another backend

#### Scenario: Backend dies after 103
- **WHEN** a backend sends 103 Early Hints and closes the connection
- **THEN** ferry repeats a GET on another backend, and the client does not get an empty 200

### Requirement: Retry budget
For R requests of a pool ferry SHALL make at most 1.2 R + 100 attempts of its own.

#### Scenario: Total outage
- **WHEN** every backend breaks every new connection
- **THEN** the number of attempts stays under the bound

### Requirement: Failures of the backend only
Only a failed dial, a connection that breaks before the response header, and the end of `response_timeout` SHALL count as a failure of the backend.

#### Scenario: Bad clients
- **WHEN** clients send malformed requests or bodies, or go away during a request
- **THEN** no backend is marked down

#### Scenario: One call is reset
- **WHEN** an HTTP/2 backend resets a call and keeps the connection
- **THEN** the backend stays up

### Requirement: An open stream ends with its backend
When a backend dies, ferry SHALL answer 502 to each request that has no response header yet, also when the client still sends its body.

#### Scenario: Client that waits
- **WHEN** a gRPC client sends one message, waits for the first answer, and the backend dies
- **THEN** the client gets an error at once

### Requirement: Failures in traffic mark a backend down
Five failures in a row SHALL mark a backend down. Good health checks SHALL mark it up. When no backend of a pool is up, ferry SHALL use all of them.

#### Scenario: Backend comes back
- **WHEN** a dead backend starts again
- **THEN** it gets traffic after `up_after` good health checks and no client gets an error

#### Scenario: Wrong health path
- **WHEN** the health check of every backend fails and the backends answer normal requests
- **THEN** the clients get the answers of the backends

### Requirement: Timeouts
ferry SHALL give up a dial after `connect_timeout` (default 1 s). After `response_timeout` without a response header (default 30 s for `http1`, none for `h2c` and `h2`) the client SHALL get 504.

#### Scenario: Backend that hangs
- **WHEN** one of three backends gets SIGSTOP at 5,000 requests per second with `least_requests`
- **THEN** at most 50 requests get a late answer or an error

### Requirement: Health checks for gRPC
`health_check` SHALL select `http`, `grpc` (`grpc.health.v1.Health/Check`) or `tcp`.

#### Scenario: Real gRPC server
- **WHEN** a backend serves only gRPC and `health_check` is `grpc`
- **THEN** it is up while it answers SERVING

### Requirement: State survives a reload
The health, latency, slots, line and budget of a pool, and the buckets of a rate limiter, SHALL survive a reload when the backend URL and the connection settings of the pool, or the route and its rate, did not change. Reloads SHALL NOT stop the health checks.

#### Scenario: Reload during an outage
- **WHEN** ferry reloads 100 times at 5,000 requests per second while one of two backends is down
- **THEN** no request fails

#### Scenario: Many reloads
- **WHEN** ferry reloads every 100 ms and a backend dies with health checks every 2 s
- **THEN** the health check still marks the backend down
