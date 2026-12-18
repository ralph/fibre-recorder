#!/bin/sh
cd "$(dirname "$0")"
run() { python3 bench.py "$@" > "res-$(echo "$*" | tr ' :' '__').json" 2>> runall.log || echo "FAILED $*" >> runall.log; }
run frcmp:12 18301 always 500 300
run frcmp:13 18302 always 500 300
run frcmp:13 18303 2m 500 300
run frcmp:12 18311 always 500 300 --strace
run frcmp:13 18312 always 500 300 --strace
run frcmp:13 18313 2m 500 300 --strace
echo ALLDONE >> runall.log
