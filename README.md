# Fibre Recorder

Records IPTV on your NAS, Raspberry Pi or Mac, whether your phone and TV are on or not.

- Takes your M3U playlist and XMLTV guide.
- Records what you choose in the guide, and follows it when a programme moves or runs late.
- Plays in Fibre Tuner on iPhone, iPad, Mac and Apple TV, even while it's still recording.
- Saves ordinary MP4 files that also play elsewhere.

It has no user interface of its own, and no channels: you need a playlist from your provider.

**Status:** not released yet. The recorder works; the part in Fibre Tuner is being built.

Website: [recorder.saltybytes.de](https://recorder.saltybytes.de), from [`website/`](website/README.md).

## Install

- [Docker](docs/guide/docker.md): Synology and other NAS, Linux, Raspberry Pi
- [Mac](docs/guide/mac.md)
- [Linux without Docker](docs/guide/linux.md)

Or let an AI agent install it: point it to [Installing with an AI agent](docs/guide/agents.md), which also sets up updates and backups.

Then: [Configuration](docs/guide/configuration.md) · [Backup](docs/guide/backup.md) · [Access from the internet](docs/guide/internet.md) · [Security](docs/guide/security.md) · [Without an app](docs/guide/api.md)

## Development

Needs Go 1.27, and ffmpeg 9.1 or later with ffprobe in the PATH (`brew install ffmpeg`; on Linux, Debian 14's `apt install ffmpeg`).

```bash
go test -race ./...
go run ./cmd/fibre-recorder serve --config .dev/config/fibre-recorder.toml --set paths.data=.dev/config --set paths.recordings=.dev/recordings
```

The first start writes `.dev/config/fibre-recorder.toml` with every setting and its default. `.dev/` is git-ignored.

Before a larger change to the scheduler, `FIBRE_EXPLORE=4 go test ./internal/scheduler -run TestExplore` goes through all sequences of four things that can happen to a recording. That takes some minutes; CI takes three.

To try the image: `docker build -t fibre-recorder:test .`, then `packaging/docker/test.sh fibre-recorder:test`.

## License

Apache License 2.0, see [LICENSE](LICENSE). The binaries also contain Go and some Go libraries, whose licenses are in [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES). The image adds Alpine Linux with ffmpeg, under their own licenses (ffmpeg there: GPL and LGPL); `apk info --license PACKAGE` in the image names each package's license, and Alpine publishes the sources at [gitlab.alpinelinux.org/alpine/aports](https://gitlab.alpinelinux.org/alpine/aports).

[Design](docs/specs/2026-12-13-fibre-recorder-design.md) · [Decisions](docs/decisions.md) · [Roadmap](docs/plans/2026-12-13-roadmap.md) · [Releasing](docs/releasing.md) · [API](api/openapi.yaml)
