# Subtitles in recordings

31 December 2026. Approved by the owner the same day. Decision 56: it supersedes decision 14 and adds an exception to decision 42.

**Goal.** A recording from an HLS channel with WebVTT subtitles keeps them. Players offer them in their subtitle menu, and they are off until somebody turns them on.

**Not in this plan.** Teletext and DVB subtitles from MPEG-TS, `stpp` (TTML in fMP4), closed captions inside the video.

## What was tried

ffmpeg 9.1 and AVPlayer on a Mac, with synthetic streams unless it says otherwise. Throwaway code, not in the repository.

| Question | Result |
|---|---|
| Can the ffmpeg process that records also read the subtitles? | **No.** When one subtitle segment didn't answer, the video stopped too: no new piece for the 40 s until the test ended. A 404 or a silent stretch did no harm. |
| Does ffmpeg use `X-TIMESTAMP-MAP`? | No. It also drops `STYLE` and `REGION` blocks. Cue settings and `<c.yellow>` stay. |
| Do cue times fit the media if the map is applied? | Yes, on one real channel: cue time - `LOCAL` + `MPEGTS` / 90000 gives the audio's timestamps, to within the accuracy of the playlist's dates. The owner compared a finished recording of a real channel by eye and ear with 0.3.0-rc.1: they fit. |
| Can a map change during a recording? | Probably: that channel's map is the start of its current 33-bit clock period (26.5 h). Calculated, not seen. |
| Does AVPlayer show WebVTT with our byte-range index? | Yes, with one `.vtt` per part, also in the second part after `EXT-X-DISCONTINUITY` and after seeking. With `X-TIMESTAMP-MAP=LOCAL:00:00:00.000,MPEGTS:0` or without a map. The same with two parts of an hour each, in the iPhone and Apple TV simulators: cues at most 0.02 s early. |
| Are they off with `DEFAULT=NO,AUTOSELECT=YES`? | Yes, on that Mac. A device with "Closed Captions + SDH" turned on may choose them itself, as it should. |

**A bug found on the way.** If ffmpeg joins a live playlist up to 10 s after the playlist's start, it counts the first piece from the playlist's start: 12 s instead of 2 s in the test. By reading, a later run of the same connection then gets a `started_at` up to 10 s late. Step 1 fixes it.

## The idea

**Go loads the subtitles itself, next to ffmpeg, not through it.** The recording's ffmpeg stays as it is.

Decision 42 says that Go does no codec or container work. WebVTT is text: Go reads the map and the cues' time lines and leaves the rest alone. A second ffmpeg process would keep to the letter of the rule, but ignore the map, lose styles, and still need Go to read the map and watch for changes.

**Rule: subtitles never cost a recording.** They have their own requests and their own goroutine, nobody waits for them while recording, and any error only means that subtitles are missing.

## Step 1: capture

- `internal/hls`: `EXT-X-MEDIA` with `TYPE=SUBTITLES`, and the variant's `SUBTITLES` group. Not part of what identifies a variant after a reconnect.
- `internal/source`: hands on the renditions of the chosen variant with their addresses. It doesn't load them, so connecting takes no longer.
- New `internal/subtitles`: one reader per rendition. It loads the playlist and each new segment through `egress`, with the same limits as everything else, and tries again after errors. Each segment's own map turns its cues into the stream's clock, so a changed map is no special case. Cues that a channel splits at its segment borders are joined again.
- On disk: `runs/NNN/subtitles-<n>.vtt` on the run's time, appended as the pictures come. `run.json` lists the files and what the channel says about each track. So a crash loses at most the last cues, and older recordings stay valid. (First idea: files on the stream's clock, to be converted by finalize. With the exact clock below, that isn't needed.)
- **The stream's time of a piece.** ffmpeg moves it to zero, and closes jumps of more than 10 s. `-copyts` would show the real one, but then ffmpeg closes no jumps. `-debug_ts` logs each packet's time before and after it was moved, and the pieces stay the same to the byte. Tried with jumps forward and back, and with the clock's wrap.
- Subtitles aren't part of the format fingerprint. Event `subtitles_missing`, once per track, with the reason.

## Step 2: finished recordings

- Finalize writes, per part and track, a file next to the video: `recording.de.vtt`, `part2.de.vtt`. A cue moves by its run's start and the lengths of the runs before it in that part, as measured for the join. What lies in a gap goes; what crosses a border is cut. Media players that look for subtitles beside a video can use the same files.
- Then a subtitle playlist per track and `master.m3u8`, all before `index.m3u8`, which stays the commit point and keeps its meaning. If the subtitles fail, the recording is finished without them.
- `master.m3u8` has `DEFAULT=NO,AUTOSELECT=YES` and the channel's language, name, `FORCED` and `CHARACTERISTICS`.
- `POST …/playback` returns `master.m3u8` if there is one, otherwise `index.m3u8` as today. Existing recordings don't change.
- `recording.json` and the API list the subtitle tracks. Deleting and cleaning up know the new files.

Release after this step. The app's rule for subtitles should ship before.

## Step 3, later: recordings still running

The same cues, as a subtitle playlist that grows with the picture's. Until then, a running recording has no subtitles, and gets them once it's finished.

## Check on devices

A synthetic recording of 2 h in two parts: one `.vtt` per part is enough in both simulators, and short segments made no difference. A folder that finalize wrote from three runs in two parts plays in AVPlayer on a Mac: subtitles off at first, each cue within 0.05 s of its place in the files. On a real iPhone, too: 30 cues, also after seeking and in the second part, at most 0.02 s early, and off at first. On 31 December 2026 the owner played a recording of a real channel, made with 0.3.0-rc.1, on an iPhone and a real Apple TV: the subtitles are offered and fit the sound. With the sound off, iOS shows them by itself ("On (Muted)").

## Done when

- A synthetic HLS source with a map far from zero gives cues within 0.1 s of a mark in picture and sound. The same after a reconnect, in a second part, with a map that changes on the way, and with a clock that wraps.
- A subtitle playlist or segment that hangs, is missing, encrypted or broken gives the same video file as a source without subtitles.
- After a crash in the middle, the subtitles from before it are there.
- iPhone, Mac and Apple TV show them, and they are off until chosen.
- Decisions, spec §6.2 to §6.4 and §7.1, `api/openapi.yaml` and the guide say so.

## Decided by the owner

1. Go may read WebVTT's time lines, as an exception to decision 42.
2. All subtitle tracks a channel offers are recorded.
3. Running recordings get them only in step 3.
