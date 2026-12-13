#!/bin/bash
set -euo pipefail
src=spike/out/src
rec=spike/out/rec

run() { # source start duration run-dir audio-args...
  local file=$1 start=$2 dur=$3 dir=$4; shift 4
  mkdir -p "$dir"
  ffmpeg -hide_banner -loglevel error -y -ss "$start" -t "$dur" -i "$file" -c copy -f mpegts - |
    ffmpeg -hide_banner -loglevel error -y -protocol_whitelist pipe,file \
      -f mpegts -i pipe:0 -map 0:v:0 -map 0:a -c:v copy "$@" \
      -f hls -hls_time 6 -hls_segment_type fmp4 -hls_fmp4_init_filename init.mp4 \
      -hls_segment_filename "$dir/seg-%05d.m4s" -hls_playlist_type event "$dir/run.m3u8"
}

rm -rf "$rec"
run $src/a-1080.ts 0 30 $rec/r1/runs/001 -c:a copy -bsf:a aac_adtstoasc
run $src/a-1080.ts 40 20 $rec/r1/runs/002 -c:a copy -bsf:a aac_adtstoasc
run $src/a-1080.ts 0 30 $rec/r2/runs/001 -c:a copy -bsf:a aac_adtstoasc
run $src/b-720.ts 30 30 $rec/r2/runs/002 -c:a copy -bsf:a aac_adtstoasc
run $src/c-mp2.ts 0 60 $rec/r3/runs/001 -c:a aac -b:a 128k

for d in $rec/*/runs/*; do
  cat "$d/init.mp4" "$d"/seg-*.m4s > "$d/run.mp4"
  printf '%s: ' "$d"; ffprobe -v error -show_entries format=duration:stream=codec_name,width,height -of compact=p=0 "$d/run.mp4" | tr '\n' ' '; echo
done
