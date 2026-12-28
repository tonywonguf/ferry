# load-balancing Specification

## Purpose

A backend that is slow or that answers with errors gets less traffic than the others, without an operator.

## Requirements

### Requirement: Latency-aware strategy
With `peak_ewma` ferry SHALL pick the backend with the lowest product of smoothed latency and open requests plus one. The latency SHALL start when the request is sent completely and end at the response header. The average SHALL decay between samples.

#### Scenario: One slow backend
- **WHEN** one of four backends takes 100 ms and the others 2 ms at 1,000 requests per second
- **THEN** p99 is under 15 ms

#### Scenario: Slow backend recovers
- **WHEN** the slow backend is fast again for 30 s
- **THEN** it gets between 15 and 35 percent of the traffic

#### Scenario: Backend that fails fast
- **WHEN** one of four backends answers 500 in less than 1 ms
- **THEN** less than 0.1 percent of the requests get a 500

#### Scenario: New backend
- **WHEN** a backend has no sample and no open request
- **THEN** it gets the next request, and while that request is open its latency counts as the mean of the others

#### Scenario: Slow upload
- **WHEN** a client needs 1 s to send its body
- **THEN** the latency of the backend does not include that second
