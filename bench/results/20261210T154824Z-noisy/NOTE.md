# Discarded pass (kept for the record)

This first full pass ran before run.sh had the quiet-machine gate. Other jobs
on the benchmark machine (container pulls and test suites) started during run 3, and the
load average rose from about 2 to above 20 (see load.log). Runs 1 and 2 were
quiet; runs 3 to 5 were not, so the confidence intervals are very wide. The
README table uses the next pass, which waits before each run until other
processes use at most 5 percent of all CPU time.
