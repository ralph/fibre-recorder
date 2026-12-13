# Fibre Recorder

A headless, self-hosted IPTV recorder. It imports M3U playlists and XMLTV guides, records programmes from MPEG-TS and HLS streams, and serves the recordings as HLS to Fibre Tuner (iPhone, iPad, Mac, Apple TV) and other clients. Runs in Docker (NAS, Linux, Raspberry Pi) and natively on a Mac.

**Status:** concept. Nothing to install yet.

- [Design spec](docs/specs/2026-12-13-fibre-recorder-design.md): what we are building
- [Decisions](docs/decisions.md): the decision log
- [Handover](docs/handover.md): the original brief

## Development

Needs Go 1.27, and ffmpeg and ffprobe in the PATH (`brew install ffmpeg`, `apt install ffmpeg`).

```bash
go test -race ./...
go run ./cmd/fibre-recorder serve --config .dev/config/fibre-recorder.toml --set paths.data=.dev/config --set paths.recordings=.dev/recordings
```

The first start writes `.dev/config/fibre-recorder.toml` with every setting and its default. `.dev/` is git-ignored.
