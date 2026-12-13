# Decisions

The running log of concept decisions. [`handover.md`](handover.md) is the original brief; where a decision here differs from it, the decision wins. The written spec will collect these once the concept is settled.

| # | Date | Decision | Changes the handover |
|---|---|---|---|
| 0 | 2026-12-13 | **Open source later, private now.** Nothing private goes into this repository or its history: no personal contact data, no real playlist or stream URLs, no credentials, no app signing identifiers, no test results naming real channels. Use `example.invalid` URLs and synthetic ffmpeg fixtures. | – |
| 1 | 2026-12-13 | **M1 records IPTV playlists.** The recorder imports M3U playlists (with XMLTV for titles and times) and records plain MPEG-TS over HTTP and HLS. DASH and DVB-I follow later. | §1 and §8 kept M3U/XMLTV out of M1 and covered only direct HLS/DASH URLs. |

## Open

- Name: "Fiber Recorder" (handover) or "Fibre Recorder" (repository, matches Fibre Tuner).
