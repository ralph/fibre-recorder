# Format changes with ffmpeg (spike, 17 December 2026)

Step 2 of [`plans/2026-12-17-ffmpeg-first.md`](../plans/2026-12-17-ffmpeg-first.md): can ffmpeg, not Go, find where a
stream's format changes and cut the recording into runs there (spec §6.3, decisions 22 and 27)? Tried with ffmpeg
9.1 on synthetic MPEG-TS: 4 s of 320×180 with stereo AAC, 4 s of 640×360 with stereo, 4 s of 320×180 with 5.1,
joined into one stream with continuous timestamps, a keyframe every second.

## What ffmpeg does by itself

With `-c copy -f hls -hls_segment_type fmp4`, one init segment covers the whole stream: the 640×360 pictures come
under a 320×180 init, and after the switch to 5.1 the audio decodes with errors ("channel element 1.0 is not
allocated"). ffmpeg doesn't start a new init on its own, so a run boundary has to come from outside the muxer.

## Signals

- **Video:** `-bsf:v extract_extradata` on a second output `-f framecrc` reports a checksum of the parameter sets at
  every keyframe ("New Extradata, 41, 0xb4990a77"). It changed exactly at both switches. No decoding.
- **Audio:** nothing comparable with `-c copy`; `aac_adtstoasc` reports its configuration once. Decoding the audio
  on a second output logs "Reconfiguring filter graph because audio parameters changed to 48000 Hz, 5.1".
- **ffprobe of a piece** (below) reports codec, size, channels, sample rate and the size of the parameter sets of
  what's in it: covers both, from a local file.

## Two stages

1. **Stage A** reads the source and cuts it, without re-encoding, into MPEG-TS pieces that each start at a keyframe:
   `-map 0 -c copy -f segment -segment_time 0.01 -segment_format mpegts -segment_list list.csv -segment_list_type csv`.
2. **Go** looks at each finished piece with ffprobe and compares the answer, a string, with the last one's. Same:
   the piece goes to the current run. Different: a new run starts with it.
3. **Stage B**, one ffmpeg per run, reads that run's pieces in order and writes the run's fMP4 segments as now.
   In the spike it read them with the `concat:` protocol; live, Go would copy whole piece files into its stdin,
   bytes it doesn't look into.

[`runs.sh`](2026-12-17-format-changes/runs.sh) does steps 2 and 3 for a folder of pieces. Result:

| Run | Pieces | Init | Decode errors |
|---|---|---|---|
| 1 | 0–3 | 320×180, stereo | 0 |
| 2 | 4–7 | 640×360, stereo | 0 |
| 3 | 8 | 320×180, stereo | 93 |
| 4 | 9–11 | 320×180, 5.1 | 0 |

Picture changes split cleanly. Audio changes split one piece late: the piece where the picture changes still
starts with the end of the stereo audio (audio runs a little behind the pictures in the stream), so ffprobe calls it
stereo, and the 5.1 audio in it decodes with errors. That is at most the audio of one picture group (0.5 to 2 s in
broadcasts), the same as the spec already accepts for the current splitter: "a change between two keyframes takes
effect at the next one".

## Costs

- Every byte is written to disk twice (the pieces, then the run's segments); pieces are deleted once stage B has
  them. A recording at 10 Mbit/s writes about 1.25 MB/s more.
- One ffprobe per piece, about one a second per recording.
- About one piece (a picture group) more delay before a segment is listed.
- Two ffmpeg processes per recording.

## One ffmpeg instead, for comparison

[`one.sh`](2026-12-17-format-changes/one.sh): 4 s with one channel layout, then 4 s with another, one ffmpeg into one
run.

| Audio | Change | Frames | Decoded |
|---|---|---|---|
| AAC | stereo → 5.1 | 378 | 189: none after the change |
| AAC | 5.1 → stereo | 378 | 189: none after the change |
| AC-3 | 2.0 → 5.1 | 252 | 252 |
| AC-3 | 5.1 → 2.0 | 252 | 252 |

AAC after the change can't be decoded with the init's configuration, until the run ends. AC-3 frames describe
themselves; whether AVPlayer goes by them or by the init wasn't tried.

## Not tried yet

An added audio track (a new PID in the PMT) and HEVC; a source that changes format while stage A runs over hours;
stage B fed through stdin while pieces arrive; what a piece of a source without video looks like (radio).
