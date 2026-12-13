#!/bin/bash
# join-b.sh <out.mp4> <run.mp4>...   FLAGS=empty|sidx
set -euo pipefail
out=$1; shift
mkdir -p "$(dirname "$out")"
case ${FLAGS:-empty} in
  empty) mov=+frag_keyframe+empty_moov+default_base_moof ;;
  sidx) mov=+frag_keyframe+global_sidx+default_base_moof ;;
esac
list=$(mktemp)
for f in "$@"; do printf "file '%s'\n" "$(cd "$(dirname "$f")" && pwd)/$(basename "$f")" >> "$list"; done
ffmpeg -hide_banner -loglevel error -y -f concat -safe 0 -i "$list" -c copy -movflags "$mov" "$out"
rm "$list"
ffprobe -v error -show_entries format=duration:stream=codec_name,width,height -of compact=p=0 "$out"
