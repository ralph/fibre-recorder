#!/bin/bash
# one.sh CODEC CH1 CH2: 4 s with CH1 channels, then 4 s with CH2, one ffmpeg into fMP4 HLS; report decoded audio.
cd "$(dirname "$0")" && d=one-$1-$2-$3 && rm -rf $d && mkdir $d && cd $d
gen() { ffmpeg -hide_banner -loglevel error -y -f lavfi -i "testsrc2=size=320x180:rate=25" -f lavfi -i sine=frequency=440:sample_rate=48000 -t 4 -c:v libx264 -g 25 -pix_fmt yuv420p -c:a $1 -ac $2 -output_ts_offset $3 -f mpegts $4; }
gen $1 $2 0 p1.ts; gen $1 $3 4 p2.ts; cat p1.ts p2.ts > in.ts
bsf=""; [ "$1" = aac ] && bsf="-bsf:a aac_adtstoasc"
ffmpeg -hide_banner -loglevel error -i in.ts -map 0 -c copy $bsf -f hls -hls_time 2 -hls_list_size 0 -hls_segment_type fmp4 -hls_segment_options use_editlist=0 -hls_segment_filename 's%d.m4s' i.m3u8 2>/dev/null
total=$(ffprobe -v error -select_streams a -count_packets -show_entries stream=nb_read_packets -of csv=p=0 i.m3u8)
ok=$(ffmpeg -v quiet -i i.m3u8 -map 0:a -f framecrc - 2>/dev/null | grep -vc "^#")
errs=$(ffmpeg -v error -i i.m3u8 -map 0:a -f null - 2>&1 | wc -l | tr -d ' ')
echo "$1 $2->$3: audio frames $total, decoded $ok, error lines $errs, init says $(ffprobe -v error -show_entries stream=channels -select_streams a -of csv=p=0 init.mp4) ch"
ffmpeg -v error -i i.m3u8 -map 0:a -f null - 2>&1 | sort | uniq -c | sort -rn | head -2
