# request-routing Specification

## Purpose

The router, the JWT rule, the rate limit and the backend see the same request. One client cannot use the memory or the time of the others.

## Requirements

### Requirement: One reading of a path
ferry SHALL answer 400 when the loose reading of a path has a dot segment, or when the decoded, the encoded-slash and the loose reading select different routes. A prefix that ends in `/` SHALL also match the path without that slash. ferry SHALL NOT change a path.

#### Scenario: Way around a protected route
- **WHEN** `/` is open, `/admin/` needs a JWT, and a client sends `/public/../admin/x`, `//admin/x`, `/x/..%2fadmin/x`, `/x/..;/admin/x`, `/;/admin/x`, `/ADMIN/x` or `/admin` without a token
- **THEN** the answer is 400 or 401 and no backend sees the request

#### Scenario: Encoded names
- **WHEN** one route covers all readings of `/files/a%2Fb` or `/caf%C3%A9`
- **THEN** the backend gets the path unchanged

### Requirement: One reading of the request
ferry SHALL pass the query as the client wrote it. ferry SHALL NOT pass `X-Original-URL`, `X-Rewrite-URL`, or a header whose name is the same as one that ferry sets when `_` is read as `-`.

#### Scenario: Query with a semicolon
- **WHEN** a client sends `/a?x=1;y=2&z=3`
- **THEN** the backend gets the same query

#### Scenario: Second name of a trusted header
- **WHEN** a client sends `X_Forwarded_For: 10.0.0.1`
- **THEN** the backend does not get this header

### Requirement: Private metrics
ferry SHALL serve `/metrics` only on `admin_listen`.

#### Scenario: Metrics on the public listener
- **WHEN** a client asks the public listener for `/metrics`
- **THEN** the request is routed like all other paths

### Requirement: Bounded work for each client
ferry SHALL limit the header size and the HTTP/2 streams of a connection. The cost of a new rate-limit key SHALL NOT grow with the number of keys. An IPv6 client SHALL be limited by its /64 network.

#### Scenario: Many rate-limit keys
- **WHEN** 200,000 different keys arrive
- **THEN** one more key costs the same as at 1,000 keys

#### Scenario: Many addresses of one IPv6 client
- **WHEN** a client uses 1,000 addresses of one /64
- **THEN** all of them share one bucket

### Requirement: Only WebSocket upgrades
ferry SHALL remove `Upgrade` from a request when its value is not `websocket`.

#### Scenario: h2c smuggling
- **WHEN** a client sends `Upgrade: h2c`
- **THEN** ferry opens no tunnel

### Requirement: Transparent encoding
ferry SHALL NOT add `Accept-Encoding` and SHALL NOT decompress an answer.

#### Scenario: Backend compresses only on request
- **WHEN** the client sends no `Accept-Encoding`
- **THEN** the backend sees none
