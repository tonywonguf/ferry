# benchmark Specification

## Purpose

Each public number about ferry can be measured again by another person, with the same scripts and with other proxies next to it.

## Requirements

### Requirement: Numbers that can be run again
Each published number SHALL come from a script in `bench/` with a load that does not wait for answers, at least 5 runs, the median and the range, and raw results in the repo. The published version of ferry, nginx, HAProxy and Caddy SHALL run on the same cores. The tables SHALL show the direct connection as the limit of the test itself.

#### Scenario: Disturbed run
- **WHEN** other programs used more than 10 percent of the CPU time just before a run, or a CPU quota stopped the run for more than 20 ms
- **THEN** the run stays in the raw results, the tables leave it out, and the report says how many runs were left out

#### Scenario: Cost of the new features
- **WHEN** the suite measures ferry
- **THEN** it also measures ferry with three backends, `peak_ewma` and `max_inflight`
