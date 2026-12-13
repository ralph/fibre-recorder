# Fiber Recorder — Engineering Handover

## 1. Mission

Build Fiber Recorder, a lightweight, self-hosted Internet TV DVR server and companion to Fiber Tuner (iOS, iPadOS, macOS, tvOS). It must also work with independent third-party clients. Users schedule recordings, browse their library, and play recordings without leaving Fiber Tuner. No Jellyfin, cloud account, subscription, or external database is required.

The initial target is unencrypted, authorized Internet TV streams (HLS and MPEG-DASH). Design for future DVB-I source discovery and programme metadata without coupling the recording engine to M3U/XMLTV or DVB-I. Do not implement DRM circumvention or redistribute broadcaster streams publicly.

## 2. Engineering decisions

- Go backend, standard `net/http` routing where practical, SQLite with migrations, FFmpeg and ffprobe subprocesses.
- Single server process with persistent jobs; no Redis, PostgreSQL, or separate worker service.
- REST/JSON API under `/api/v1`, versioned OpenAPI contract; HLS playback compatible with AVPlayer on Apple platforms.
- Primary storage: HLS recording directories and SQLite metadata. No mandatory transcoding; stream copy where compatible. Optional MP4 export in a later milestone.
- Docker OCI images for `linux/amd64` and `linux/arm64`, published to GitHub Container Registry (GHCR). Synology Container Manager / Docker Compose deployment.
- UTC timestamps internally, RFC 3339 externally; client handles display time zones.
- Proposed license: MIT (confirm before public release). Proposed repository: `fiber-recorder`; owner is not specified. Use placeholders until repository exists.
- No frontend required for v1. A minimal health endpoint and documented CLI/container configuration are sufficient.

## 3. Architecture

```text
Fiber Tuner / third-party clients
     | REST + authenticated HTTP HLS
     v
API / authentication / media serving
     |                   |
SQLite + scheduler       recording library
     |                   ^
source resolver -> FFmpeg supervisor -> HLS segment writer
     ^
Direct URL now; XMLTV / DVB-I adapters later
```

Suggested repository layout:

```text
cmd/fiber-recorder/
internal/api/
internal/auth/
internal/config/
internal/store/
internal/scheduler/
internal/source/
internal/recorder/
internal/media/
internal/discovery/
internal/testutil/
api/openapi.yaml
migrations/
Dockerfile
compose.yaml
.github/workflows/ci.yml
.github/workflows/release.yml
README.md
LICENSE
```

Use clear interfaces around source resolution, process execution and clock so scheduling and failure handling are testable. Avoid speculative abstraction beyond those boundaries.

## 4. Core domain and persistence

Recording fields: server-generated UUID, title, optional description/channel name/channel ID, optional artwork reference, source specification, scheduled start/end UTC, pre/post padding seconds, created/updated timestamps, actual capture start/end, status, failure reason, captured duration, bytes, optional media metadata, relative storage path, and optional source programme metadata. Persist recording status and progress periodically; SQLite WAL on local storage with transactions and busy timeout. Never expose absolute filesystem paths or source credentials to clients.

Statuses: `scheduled`, `recording`, `finalizing`, `completed`, `partial`, `failed`, `cancelled`. Document permitted transitions and use atomic state transitions; deletion is a separate operation. `partial` means playable material exists but the requested capture was incomplete. A missed window must not silently become `completed`.

Store playback progress separately by recording and user/profile (initially one default household profile). Use optimistic versioning or timestamps to prevent stale updates. Position is seconds on the recorded media timeline, not wall-clock broadcast time.

Source is a discriminated union:

```json
{"type":"direct","stream_url":"https://example.invalid/live.m3u8","protocol":"auto"}
```

Reserve future source types `iptv` and `dvb-i`; do not advertise them as supported until implemented. Optional programme reference can contain EPG URL, channel ID, scheduled occurrence, content/series CRID and service ID. A CRID may identify content rather than a unique broadcast. XMLTV has no mandatory programme ID. Store a metadata snapshot even when EPG later changes.

## 5. REST API

Use JSON, documented schemas and consistent errors (prefer RFC 9457 problem details). IDs are opaque. Support pagination on lists, status filters and stable ordering. Create accepts an idempotency key (persist key and payload fingerprint; conflicting reuse returns 409). Return 201 for creation and 202 for asynchronous operations where appropriate.

| Method | Path | Purpose |
|---|---|---|
| GET | `/healthz` | Liveness, no sensitive info |
| GET | `/readyz` | Database/storage readiness |
| GET | `/api/v1/info` | Version, server identity, capabilities, supported source/protocol types, limits |
| POST | `/api/v1/recordings` | Schedule or start recording |
| GET | `/api/v1/recordings` | List planned, active and historical recordings |
| GET | `/api/v1/recordings/{id}` | Details and playback availability |
| PATCH | `/api/v1/recordings/{id}` | Edit pending schedule/metadata; restrict active edits |
| POST | `/api/v1/recordings/{id}/cancel` | Cancel a scheduled or active recording |
| DELETE | `/api/v1/recordings/{id}` | Delete metadata and media safely; reject active jobs until cancelled |
| GET | `/api/v1/recordings/{id}/thumbnail` | Thumbnail when available |
| POST | `/api/v1/recordings/{id}/playback` | Create scoped playback session, return HLS URL and expiry |
| GET | `/api/v1/recordings/{id}/progress` | Resume position |
| PUT | `/api/v1/recordings/{id}/progress` | Update resume position (milestone 2) |

Progress endpoints may be deferred with capability flags. Do not return nonfunctional playback links.

Example create request (illustrative, not a real stream):

```json
{
  "title": "Sportschau",
  "channel": {"name":"Das Erste","id":"DasErste.de"},
  "start_at":"2026-12-19T17:30:00Z",
  "end_at":"2026-12-19T19:00:00Z",
  "padding_before_seconds":120,
  "padding_after_seconds":600,
  "source":{"type":"direct","stream_url":"https://example.invalid/live.m3u8","protocol":"auto"}
}
```

Example response fields:

```json
{
  "id":"019bc291-8a12-7000-8000-0123456789ab",
  "title":"Sportschau",
  "status":"completed",
  "duration_seconds":6180,
  "size_bytes":3200000000,
  "playback_available":true,
  "thumbnail_available":true,
  "resume_position_seconds":0
}
```

Playback session response: `url`, `expires_at`, `format: "hls"`. URLs can be relative to the configured server origin; document resolution. Playback must be usable by AVPlayer without relying on undocumented propagation of custom HTTP headers to segments. Use scoped signed session paths or signed URLs covering all playlist/segment/init requests; test seeking, reconnects and expiry/renewal. Never put the long-lived API token in media URLs.

## 6. Scheduling and recording engine

- Effective window = scheduled start minus padding, scheduled end plus padding. Validate duration, padding, source, resource limits and allowed protocols. Immediate recording may use current server time; if a start is already past but end is future, explicitly mark missing time.
- Persist schedules before acknowledging requests. On startup reconcile interrupted processes and active jobs; resume within the remaining window when safe, otherwise finalize as partial/failed. Do not pretend missed content was recorded.
- Concurrent recordings subject to configurable limit (default proposal: 2). Define deterministic conflict handling; reject or explicitly report conflicts, never silently drop jobs.
- Resolve stream at capture start. Direct URLs initially; future source adapters can refresh stream locators. Support HLS and DASH input via FFmpeg. Probe input with bounded timeout and select video/audio tracks deterministically. Prefer compatible H.264/AAC for Apple playback; preserve compatible alternate tracks where practical. Define behavior for HEVC, AC-3, subtitles and incompatible codecs; report unsupported formats rather than silently losing tracks. Full multi-rendition/multi-audio support can follow.
- Use FFmpeg argument arrays (no shell interpolation), process groups, bounded stderr/progress capture, graceful termination then forced kill. Use wall-clock deadline, not merely accumulated media duration. Retry transient errors with bounded backoff until end of window; no busy loops.
- Stream copy (`-c copy`) is the default when compatible. HLS segmentation depends on source keyframes; do not promise exact segment durations or universally compatible remuxing. Validate actual output with ffprobe and playback tests. Explicit optional audio/video conversion is a future policy, not hidden default.
- Write into recording-specific directories under configured media root. Use atomic playlist publication, unique segment names across retries, and recovery journals/metadata. Never overwrite prior segments when reconnecting. Preserve discontinuities appropriately and validate HLS timeline across restarts. Completed playlists have `#EXT-X-ENDLIST`.
- Initial release must reliably play completed recordings. Playback during capture is milestone 2: use an append-only event playlist (not a sliding window), with segments retained from start and discontinuities handled. Finalize as finite VOD when appropriate. Keep live-recording media availability distinct from completion status.
- Generate thumbnail and metadata asynchronously after capture; thumbnail failure must not invalidate playable video.
- Monitor disk space and reserve margin. On low space terminate safely, preserve playable partial media, and expose reason. No automatic deletion of user recordings unless explicitly configured in a future feature.

## 7. Security and network model

Private LAN / VPN deployment by default. API uses a high-entropy bearer token provided by environment or secret file; constant-time validation; no hard-coded default secret. Document TLS via trusted reverse proxy or VPN, and the risks of plain HTTP. Never auto-publish NAS to the internet. Redact tokens and signed stream URLs from logs.

Direct stream URLs create an SSRF risk. Default to HTTP(S) public Internet sources only; reject loopback, link-local, private, reserved and metadata addresses (IPv4/IPv6), unsafe redirects and protocols. Validate nested HLS/DASH references, redirects and DNS rebinding at connection time, not just initial URL. FFmpeg protocol whitelists alone are not sufficient. Implement a constrained fetch/egress layer or sandbox that enforces destination policy for all FFmpeg requests; if not yet available, do not claim arbitrary untrusted URL ingestion is safe. Explicit trusted LAN-source allowlist may be added for household deployments; no unrestricted default. Restrict resource usage, path traversal, symlink escapes, playlist sizes, subprocess privileges and request sizes. Protect all media and thumbnail endpoints. No Docker socket, privileged container or unnecessary capabilities.

Bonjour/mDNS discovery is desirable. Advertise proposed `_fiber-recorder._tcp` with version and stable server ID, never credentials. Discovery is optional, not authentication. Synology bridge networking may not propagate multicast; document manual server URL fallback and optional host networking/mDNS relay configuration. Coordinate Apple local-network permissions, Bonjour declarations and ATS policy with Fiber Tuner; do not broadly disable ATS without need.

## 8. DVB-I future compatibility

DVB-I is a service discovery/content guide standard, not a new codec. IP service instances commonly use DASH; some may offer HLS. Not all DVB-I services are IP or recordable, and DRM-protected services are out of scope.

Define a resolver interface receiving a source reference and returning a validated media locator, protocol, expiry and relevant metadata. Direct resolver ships first. Future DVB-I resolver selects an authorized compatible IP service instance from a service list, refreshes the locator near recording time, and uses programme occurrence metadata to reconcile schedule changes. Future XMLTV resolver similarly uses channel ID and occurrence. Do not identify an airing using CRID alone or assume channel/start hashes survive schedule changes. Preserve original source and resolved metadata separately. EPG updates must be explicit, bounded and observable; avoid silently changing user intent.

Optional later feature: DASH-to-HLS live gateway for Fiber Tuner. It is not required for DVR MVP and must have separate capacity/lifecycle controls.

## 9. Docker and Synology

Multi-stage Docker build, pinned toolchain/base images and dependencies; use a maintained distro providing FFmpeg/ffprobe for both architectures. Non-root runtime, writable `/data` and `/recordings`, read-only root filesystem where practical, temporary filesystem for transient work. Graceful shutdown, init/reaping support and health check. Build version/commit injected into binary and OCI labels. Default internal HTTP port proposal: 8080. Persist DB and media outside container.

Example Compose (replace owner and configure NAS folder permissions):

```yaml
services:
  fiber-recorder:
    image: ghcr.io/OWNER/fiber-recorder:latest
    restart: unless-stopped
    init: true
    ports:
      - "8080:8080"
    environment:
      FIBER_RECORDER_API_TOKEN: ${FIBER_RECORDER_API_TOKEN:?set a secret}
      FIBER_RECORDER_DB_PATH: /data/fiber-recorder.db
      FIBER_RECORDER_MEDIA_DIR: /recordings
      FIBER_RECORDER_MAX_CONCURRENT: "2"
    volumes:
      - ./data:/data
      - ./recordings:/recordings
    security_opt:
      - no-new-privileges:true
    cap_drop:
      - ALL
```

For production document pinning a specific release tag, `.env` permissions, NAS bind-mount paths/ACLs and backup/restore. SQLite backups must use a consistent backup method (not copy an active DB alone). Test upgrades and migration failures. Older 32-bit ARM NAS models are not supported initially. No claim of support for every Synology model.

## 10. GitHub Actions / releases

CI on pull requests and main pushes: `gofmt` check, `go vet`, unit and integration tests (including race detector where supported), OpenAPI validation, Docker build, vulnerability scanning, and synthetic HLS/DASH fixtures. Use Go module lock/checksum data and pinned action SHAs. No publish permissions on untrusted PR workflows.

Release workflow triggered by protected SemVer tags `v*` (e.g. `v0.1.0`); optionally use manual workflow dispatch to validate/create a release tag, but avoid duplicate publish triggers. A maintainer chooses the version/tag; all artifacts and the GitHub Release are generated automatically thereafter. Validate tag syntax and release commit; run CI gates before publication.

- Use Docker Buildx with QEMU or native builders; build and smoke-test `linux/amd64` and `linux/arm64` variants, publish a single multi-platform manifest to `ghcr.io/<owner>/fiber-recorder`.
- Tag exact SemVer (`0.1.0`, optionally `v0.1.0`); optional major/minor aliases. Only stable releases update `latest`; prereleases use exact tags and never replace stable aliases. Prevent older release reruns from overwriting newer aliases. Keep immutable digest available.
- Use least privilege (`contents: read`, `packages: write` for publishing; `contents: write` only for release creation). Enable provenance/SBOM attestations where supported. Publish public GHCR package if intended; GitHub package visibility may require one-time owner configuration.
- Create GitHub Release automatically after image publication and smoke verification. Generate release notes from PRs/commits; include image tags/digest, architecture support, upgrade notes and Compose example. Attach checksummed Compose/OpenAPI artifacts; optional standalone binaries later.
- Document `docker pull ghcr.io/OWNER/fiber-recorder:0.1.0` and Synology Container Manager Project installation. Test on actual ARM64/AMD64 hardware where available; emulation alone is not certification.

Do not invent repository credentials, publish under an unknown owner, or create a release without an explicit tag/version. Workflow must be runnable by maintainers without local Docker builds.

## 11. Milestones and acceptance criteria

### M1 — usable DVR (first release)
Direct HLS/DASH scheduling, persistent jobs, concurrency, restart recovery, completed HLS playback, listing/details/cancel/delete, token auth, metadata and thumbnails, documented OpenAPI, Compose deployment, multi-arch release pipeline. Manual server connection from Fiber Tuner; Bonjour if validated, otherwise M2. No UI dependency.

Acceptance: schedule two overlapping synthetic broadcasts; restart container before and during capture; verify deterministic recovery/status, valid playlists and seeking; stop/cancel and delete safely; simulate broken source, disk exhaustion and missed start; verify authentication on every media request; verify SSRF protection including redirects and nested manifests; run the image on both target architectures. Test playback on actual AVPlayer clients (at least iOS/macOS/tvOS where available), not only ffprobe. Record any untested platform explicitly. GitHub tag produces a usable GHCR manifest and GitHub Release.

### M2 — household experience
Growing-recording playback from beginning, resume position across devices, Bonjour discovery, session renewal, robust alternate audio/subtitles support, richer diagnostics. Test seeking back to start while recording and seamless finalization. Consider MP4 export.

### M3 — intelligent scheduling
XMLTV refresh, recurring time-based rules, EPG-based series recording, DVB-I service/content guide adapters. Test real DVB-I feeds when authorized and available; document unsupported DRM/transport cases. No dependency on DVB-I availability for M1.

### M4 — optional live timeshift/gateway
DASH-to-HLS live gateway, rolling timeshift buffers and capacity management. Separate lifecycle from scheduled recordings.

## 12. Coding-agent instructions / definition of done

1. Inspect existing repository, if any; preserve unrelated work. If empty, initialize structure and document assumptions in ADRs.
2. Implement M1 in small reviewable commits, with tests from the beginning. Do not attempt all milestones at once.
3. Establish OpenAPI contract and source/status model early; keep Fiber Tuner integration decoupled. Use generated fixtures or authorized streams; never make CI dependent on German broadcaster availability.
4. Provide README quick start, API examples, config reference, troubleshooting, storage/backup notes, security threat model, deployment and release docs.
5. Produce runnable code, not just scaffolding. Run tests/builds and report actual results, unresolved issues, and commands. Never claim real-device or Synology testing that was not performed.
6. Before first public release, confirm owner, license, GitHub package visibility, version, supported NAS architectures, and actual Apple playback results. Mark proposed defaults and deferred capabilities clearly.

First integration target: Fiber Tuner can connect to a configured recorder, discover capabilities, schedule a programme using its known stream URL and EPG times, list recordings, request a playback session, open the returned HLS URL in its existing player, and delete recordings — without requiring another app.
