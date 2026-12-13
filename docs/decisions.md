# Decisions

The running log of concept decisions. [`handover.md`](handover.md) is the original brief; where a decision here differs from it, the decision wins. The written spec will collect these once the concept is settled.

| # | Date | Decision | Changes the handover |
|---|---|---|---|
| 0 | 2026-12-13 | **Open source later, private now.** Nothing private goes into this repository or its history: no personal contact data, no real playlist or stream URLs, no credentials, no app signing identifiers, no test results naming real channels. Use `example.invalid` URLs and synthetic ffmpeg fixtures. | – |
| 1 | 2026-12-13 | **M1 records IPTV playlists.** The recorder imports M3U playlists (with XMLTV for titles and times) and records plain MPEG-TS over HTTP and HLS. DASH and DVB-I follow later. | §1 and §8 kept M3U/XMLTV out of M1 and covered only direct HLS/DASH URLs. |
| 2 | 2026-12-13 | **Clients push playlists over the API.** A client (Fibre Tuner, a third-party app, `curl`) adds a playlist with its URL and optional guide URL; the recorder stores them and resolves fresh stream URLs from the playlist at capture time. No recorder-side playlist configuration. Playlist and guide URLs are secrets: never returned in full, never logged. | §4–5 had a stream URL per recording only. |
| 3 | 2026-12-13 | **LAN sources are allowed by default.** Public and private addresses (RFC 1918, IPv6 ULA) may be recorded out of the box, because household sources (TVHeadend, Enigma2, SAT>IP gateways) live on the LAN and only the token holder can add playlists. Always blocked, including after redirects and in nested manifests: loopback, link-local, cloud metadata addresses, multicast/reserved ranges, and the recorder's own addresses. A config switch restricts sources to public addresses. | §7 rejected private addresses by default with an opt-in allowlist. |
| 4 | 2026-12-13 | **A finished recording is one MP4 plus a byte-range HLS index.** Capture writes fMP4 HLS segments (restart-safe, playable while recording). On completion the recorder joins them into one `.mp4` and serves HLS from it with `#EXT-X-BYTERANGE`, so NAS users get ordinary video files. The track set (one video, chosen audio and subtitle tracks) and, for HLS sources, one variant are locked when capture starts. Only when a restart finds a different format (codec, resolution, track layout) does a new part file begin (`part2.mp4`); the index spans all parts with `#EXT-X-DISCONTINUITY`, and clients see one recording. **M1 acceptance includes an early device spike:** AVPlayer on a real Apple TV and iPhone plays a byte-range fMP4 index, seeks, and crosses a discontinuity. | §2/§6 kept the HLS folder as the final form, with MP4 export later. |

## Open

- Name: "Fiber Recorder" (handover) or "Fibre Recorder" (repository, matches Fibre Tuner).
