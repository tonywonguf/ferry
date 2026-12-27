# lifecycle Specification

## Purpose

A stop of the process does not cut requests that are open.

## Requirements

### Requirement: Drain on SIGTERM
On SIGTERM or SIGINT ferry SHALL stop to accept connections. It SHALL exit when the requests in flight and the open WebSocket connections are finished, or after 10 seconds.

#### Scenario: Slow request
- **WHEN** SIGTERM arrives while a request waits for its backend
- **THEN** the client gets the full answer and ferry exits with code 0

#### Scenario: Open WebSocket
- **WHEN** SIGTERM arrives while a WebSocket is open and the client closes it 1 s later
- **THEN** all messages of that second arrive
