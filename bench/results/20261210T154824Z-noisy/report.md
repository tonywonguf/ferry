| scenario | mode | runs | RPS | p50 µs | p99 µs | p99.9 µs | added p50 µs | added p99 µs | errors |
|---|---|---|---|---|---|---|---|---|---|
| direct | http1, closed loop c=32 | 5 | 50422 ± 22202 | 483 ± 205 | 3738 ± 2883 | 6579 | baseline | baseline | 0 |
| direct@5000rps | http1, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 405 ± 137 | 2347 ± 1611 | 3682 | -78 | -1391 | 0 |
| tcp-relay | http1, closed loop c=32 | 5 | 43491 ± 19652 | 624 ± 259 | 3652 ± 2457 | 6868 | +141 | -86 | 0 |
| tcp-relay@5000rps | http1, open loop 5000 rps, c=64 | 5 | 5000 ± 1 | 471 ± 245 | 3266 ± 3516 | 6222 | -12 | -472 | 0 |
| ferry | http1, closed loop c=32 | 5 | 12376 ± 5585 | 2647 ± 1308 | 8945 ± 4780 | 12895 | +2164 | +5208 | 0 |
| ferry@5000rps | http1, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 956 ± 736 | 13341 ± 16145 | 24588 | +473 | +9604 | 0 |
| ferry-jwt-rl | http1, closed loop c=32 | 5 | 11584 ± 5016 | 2805 ± 1367 | 9645 ± 5376 | 13636 | +2322 | +5907 | 0 |
| ferry-jwt-rl@5000rps | http1, open loop 5000 rps, c=64 | 5 | 4999 ± 3 | 1732 ± 1480 | 31515 ± 35965 | 52281 | +1249 | +27777 | 0 |
| direct-h2c-grpc | h2c grpc, closed loop c=32 | 5 | 13712 ± 6996 | 2476 ± 1030 | 6314 ± 3957 | 9278 | +1993 | +2577 | 0 |
| direct-h2c-grpc@5000rps | h2c grpc, open loop 5000 rps, c=64 | 5 | 5000 ± 0 | 779 ± 479 | 6493 ± 6854 | 10047 | +296 | +2755 | 0 |
| ferry-h2c-grpc | h2c grpc, closed loop c=32 | 5 | 6853 ± 3442 | 5114 ± 2321 | 12096 ± 8117 | 17652 | +4631 | +8358 | 0 |
| ferry-h2c-grpc@5000rps | h2c grpc, open loop 5000 rps, c=64 | 5 | 4821 ± 490 | 163025 ± 437930 | 467256 ± 918436 | 515102 | +162542 | +463518 | 0 |

Values are mean ± half width of the 95% confidence interval (Student t) over the runs. Added latency is the difference of means to `direct`.

## Machine
```
CPU(s):                                  16
Model name:                              AMD Ryzen 7 4800H with Radeon Graphics
Thread(s) per core:                      2
Core(s) per socket:                      8
CPU(s) scaling MHz:                      121%
nproc: 16
kernel: 6.12.118+deb13-amd64
go binaries: static, GOOS=linux GOARCH=amd64 CGO_ENABLED=0
governor: schedutil
load at start: 3.26 1.34 0.68 2/922 4122655
load at end: 23.33 18.16 9.68 22/1027 643180
```
Settings: RUNS=5 DUR=10s WARM=2s CONC=32 RATE=5000 RATE_CONC=64 backend CPUs 2-5, proxy CPUs 6-9, load CPUs 10-15
