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

Values are mean ± half width of the 95% confidence interval (Student t) over the runs. Added latency is the difference of means to the scenario with the same mode whose name starts with `direct`.

## Machine
```
CPU(s):                                  16
Model name:                              AMD Ryzen 7 4800H with Radeon Graphics
Thread(s) per core:                      2
Core(s) per socket:                      8
CPU(s) scaling MHz:                      138%
nproc: 16
kernel: 6.12.118+deb13-amd64
go binaries: static, GOOS=linux GOARCH=amd64 CGO_ENABLED=0
governor: schedutil
load at start: 13.84 16.24 10.28 20/987 1033459
load at end: 4.56 4.23 3.42 1/890 3245032
```
Runs marked noisy (other load above MAX_BUSY before the run): 0
Settings: MAX_BUSY=5% MAX_WAIT=21600s RUNS=5 DUR=10s WARM=2s CONC=32 RATE=5000 RATE_CONC=64 backend CPUs 2-5, proxy CPUs 6-9, load CPUs 10-15
