<p align="center">
  <a href="https://recorder.saltybytes.de"><img src="docs/images/banner.svg" alt="A small home server with a red recording light. A yellow cable leads from it to a TV, a tablet and a phone." width="100%"></a>
</p>

<h1 align="center">Fibre Recorder</h1>

<p align="center">
  <strong>Records your TV. Even when it’s off.</strong><br>
  A small, free server that records IPTV on your NAS, Raspberry Pi or Mac.<br>
  Choose and watch on iPhone, iPad, Mac and Apple TV.
</p>

<p align="center">
  <a href="https://github.com/ralph/fibre-recorder/releases/latest"><img src="https://img.shields.io/github/v/release/ralph/fibre-recorder?color=7A68B8" alt="Latest release"></a>
  <a href="https://github.com/ralph/fibre-recorder/actions/workflows/ci.yml"><img src="https://github.com/ralph/fibre-recorder/actions/workflows/ci.yml/badge.svg?branch=main" alt="Tests"></a>
  <a href="https://hub.docker.com/r/ralph/fibre-recorder"><img src="https://img.shields.io/docker/image-size/ralph/fibre-recorder/latest?arch=amd64&label=docker&color=7A68B8" alt="Size of the Docker image"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-Apache_2.0-7A68B8" alt="License: Apache 2.0"></a>
</p>

<p align="center">
  <a href="#quick-start">Quick start</a> ·
  <a href="#guides">Guides</a> ·
  <a href="https://recorder.saltybytes.de">Website</a> ·
  <a href="https://github.com/ralph/fibre-recorder/issues">Issues</a>
</p>

---

Fibre Recorder is the companion to [Fibre Tuner](https://fibretuner.saltybytes.de/en/), an IPTV player for Apple devices:

1. **Choose.** Tap a programme in the app’s guide, or record what you’re watching right now.
2. **Record.** The recorder fetches the stream itself, at the right time. Your devices can sleep.
3. **Watch.** On any of your devices, even while it’s still recording.

## Why you’ll like it

- 📺 **Follows the guide.** When a programme moves or runs late, the recording does too.
- ⏯️ **Carry on anywhere.** Start a recording on one device and go on at the same place on another (Fibre Tuner 1.0.4 or later).
- 🎬 **Ordinary files.** Recordings are MP4 files in a folder you choose. They play elsewhere as well.
- 💬 **With subtitles.** If an HLS channel sends subtitles as WebVTT, finished recordings offer them too (0.3.0 or later).
- 🏠 **Stays at home.** No account and no cloud: recordings and settings stay on your own device.
- 👨‍👩‍👧 **For the whole household.** Everyone connects their own app. Share all recordings, or keep them [separate](docs/guide/configuration.md#recording).
- 🌙 **Looks after itself.** With Docker, updates can install themselves at night, and never in the middle of a recording.
- 🔧 **Open.** Apache 2.0, with an [HTTP API](docs/guide/api.md) for everything the app does.

## Quick start

**You need** a computer that’s on when the programme is, your M3U playlist (and an XMLTV guide, to record from the guide), and Fibre Tuner 1.0.3 or later:

<a href="https://apps.apple.com/app/id6842379116"><img src="website/public/assets/app-store-badge-en.svg" alt="Download Fibre Tuner on the App Store" height="40"></a>

**1. Start the recorder**, with Docker on Linux or a Raspberry Pi (64-bit):

```bash
mkdir -p fibre-recorder/config fibre-recorder/recordings
cd fibre-recorder
curl -fLO https://github.com/ralph/fibre-recorder/releases/latest/download/compose.yaml
id   # if it isn't uid=1000 gid=1000, change "user:" in compose.yaml
docker compose up -d
```

or on a Mac, with [Homebrew](https://brew.sh):

```bash
brew install ralph/fibre-recorder/fibre-recorder
brew services start fibre-recorder
```

On a Synology, follow the [step-by-step guide](docs/guide/docker.md#synology-dsm-74-or-later).

**2. Get a pairing code:**

```bash
docker exec fibre-recorder fibre-recorder pair   # Docker
fibre-recorder pair                              # Mac
```

**3. Enter it in Fibre Tuner**, in *Settings*, *Recorder*. The app finds the recorder on your network by itself. That’s it: pick something in the guide and record it.

> [!TIP]
> Rather not do it yourself? Point an AI agent to [Installing with an AI agent](docs/guide/agents.md). It sets up updates and backups too, and never asks for your passwords.

## Guides

| Install | Use |
|---|---|
| [Docker](docs/guide/docker.md): Synology and other NAS, Linux, Raspberry Pi | [Configuration](docs/guide/configuration.md): every setting and its default |
| [Mac](docs/guide/mac.md): Apple silicon and Intel | [Backup](docs/guide/backup.md) |
| [Linux without Docker](docs/guide/linux.md): with systemd | [Access from the internet](docs/guide/internet.md) and [Security](docs/guide/security.md) |
| [With an AI agent](docs/guide/agents.md) | [Without an app](docs/guide/api.md): the API with `curl` |

## Good to know

**Where do the channels come from?** From your playlist. The recorder comes with no channels: you need a playlist from your TV provider or your own server.

**Does it have a user interface?** No. Fibre Tuner is its user interface, and there’s the API.

**How many recordings at the same time?** Two, unless you [change it](docs/guide/configuration.md#recording). Your provider may allow fewer.

## Contributing

Found a bug, or missing something? [Open an issue](https://github.com/ralph/fibre-recorder/issues).

To work on the code, you need Go 1.27, and ffmpeg 9.1 or later with ffprobe in the PATH (`brew install ffmpeg`; on Linux, Debian 14's `apt install ffmpeg`).

```bash
go test -race ./...
go run ./cmd/fibre-recorder serve --config .dev/config/fibre-recorder.toml --set paths.data=.dev/config --set paths.recordings=.dev/recordings
```

The first start writes `.dev/config/fibre-recorder.toml` with every setting and its default. `.dev/` is git-ignored.

Before a larger change to the scheduler, `FIBRE_EXPLORE=4 go test ./internal/scheduler -run TestExplore` goes through all sequences of four things that can happen to a recording. That takes some minutes; CI takes three.

To try the image: `docker build -t fibre-recorder:test .`, then `packaging/docker/test.sh fibre-recorder:test`.

[Design](docs/specs/2026-12-13-fibre-recorder-design.md) · [Decisions](docs/decisions.md) · [Roadmap](docs/plans/2026-12-13-roadmap.md) · [Releasing](docs/releasing.md) · [API](api/openapi.yaml) · [Website source](website/README.md)

## License

Apache License 2.0, see [LICENSE](LICENSE). The binaries also contain Go and some Go libraries, whose licenses are in [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES). The image adds Alpine Linux with ffmpeg, under their own licenses (ffmpeg there: GPL 3); their texts, a list of the packages and where their sources are, are in [`packaging/licenses`](packaging/licenses/README), in the image under `/usr/share/doc/fibre-recorder/alpine`.
