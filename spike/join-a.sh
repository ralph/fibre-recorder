#!/bin/bash
set -euo pipefail
out=$1 part=$2; shift 2
mkdir -p "$out"
list=$(mktemp)
for f in "$@"; do printf "file '%s'\n" "$(cd "$(dirname "$f")" && pwd)/$(basename "$f")" >> "$list"; done
ffmpeg -hide_banner -loglevel error -y -f concat -safe 0 -i "$list" -c copy \
  -f hls -hls_segment_type fmp4 -hls_flags single_file -hls_time 6 -hls_playlist_type vod \
  -hls_segment_filename "$out/$part.mp4" "$out/$part.m3u8"
rm "$list"
ffprobe -v error -show_entries format=duration:stream=codec_name,width,height -of compact=p=0 "$out/$part.mp4"
head -12 "$out/$part.m3u8"
