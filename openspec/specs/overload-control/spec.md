# overload-control Specification

## Purpose

When clients want more than the backends can do, the backends still do useful work, and the other requests get a fast refusal.

## Requirements

### Requirement: Limit for each backend
With `max_inflight` ferry SHALL send a backend no new request while that number of requests waits there for a response header.

#### Scenario: Open streams and slow uploads
- **WHEN** streams stay open after the response header, or clients send their bodies slowly
- **THEN** they hold no slot

#### Scenario: Clients go away
- **WHEN** 10,000 requests end in random ways (answer, cancel, broken connection)
- **THEN** no slot is in use at the end

### Requirement: Short line
When all backends that are up are full, a request SHALL wait in one line for at most 100 ms, or for at most 5 ms when the line was not empty for 100 ms. After that ferry SHALL answer 503 with `Retry-After: 1`.

#### Scenario: Two and three times the capacity
- **WHEN** clients offer 2 or 3 times the capacity of the backends
- **THEN** at least 95 percent of the capacity is answered within 100 ms

#### Scenario: Under the capacity
- **WHEN** clients offer 0.7 times the capacity
- **THEN** less than 0.1 percent of the requests is refused

#### Scenario: One backend down, the others full
- **WHEN** one backend is marked down and the others are at the limit
- **THEN** new requests wait in the line and do not go to the backend that is down

### Requirement: Off by default
Without `max_inflight` ferry SHALL NOT refuse requests because of load.

#### Scenario: Old configuration
- **WHEN** a pool has no `max_inflight`
- **THEN** every request goes to a backend
