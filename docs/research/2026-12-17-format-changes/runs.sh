#!/bin/bash
# runs.sh DIR: group keyframe pieces (list.csv) into runs by an ffprobe fingerprint, write fMP4 per run, report.
cd "$1" || exit 1
rm -rf run*
fp() { ffprobe -v error -show_entries stream=codec_name,width,height,channels,sample_rate,extradata_size -of csv=p=0 "$1" | tr '\n' ';'; }
prev=""; n=0
for f in $(cut -d, -f1 list.csv); do
  cur=$(fp "$f"); if [ "$cur" != "$prev" ]; then n=$((n+1)); mkdir run$n; fi
  echo "$f" >> run$n/pieces; prev=$cur
done
for d in run*; do
  echo "$d: $(tr '\n' ' ' < $d/pieces)"
  (cd $d && ffmpeg -hide_banner -loglevel error -i "concat:$(sed 's|^|../|' pieces | paste -sd'|' -)" -map 0 -c copy -bsf:a aac_adtstoasc \
     -f hls -hls_time 2 -hls_list_size 0 -hls_segment_type fmp4 -hls_segment_options use_editlist=0 -hls_segment_filename 's%d.m4s' i.m3u8 2>&1 | grep -v DTS | head -2
   echo "  init: $(ffprobe -v error -show_entries stream=codec_type,width,height,channels -of csv=p=0 init.mp4 | tr '\n' ' ')  decode errors: $(ffmpeg -v error -i i.m3u8 -f null - 2>&1 | wc -l | tr -d ' ')")
done
