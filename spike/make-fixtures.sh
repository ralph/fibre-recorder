#!/bin/bash
# Generates 60-second MPEG-TS test sources with a visible frame counter and a beep.
set -euo pipefail
out=spike/out/src
mkdir -p "$out"

make() { # name size audio-args...
  local name=$1 size=$2; shift 2
  ffmpeg -hide_banner -loglevel error -y \
    -f lavfi -i "testsrc=size=${size}:rate=25" \
    -f lavfi -i "sine=frequency=1000:sample_rate=48000" \
    -t 60 -c:v libx264 -pix_fmt yuv420p -g 50 -keyint_min 50 -sc_threshold 0 -b:v 6M \
    "$@" -f mpegts "$out/$name.ts"
}

make a-1080 1920x1080 -c:a aac -b:a 128k
make b-720 1280x720 -c:a aac -b:a 128k
make c-mp2 1920x1080 -c:a mp2 -b:a 192k
ls -l "$out"
