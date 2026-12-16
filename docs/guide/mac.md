# Mac

Needs [Homebrew](https://brew.sh), which also installs ffmpeg.

```bash
brew install ralph/fibre-recorder/fibre-recorder
brew services start fibre-recorder
```

It runs in the background from now on, whenever you are signed in.

**Pair Fibre Tuner:** run this and enter the code in the app.

```bash
fibre-recorder pair
```

macOS may ask whether `fibre-recorder` may accept connections and find devices on your local network. Allow both. Otherwise apps don't find it, and sources on your network don't work. You can change it later in System Settings, *Privacy & Security*, *Local Network*, and in *Network*, *Firewall*.

**The Mac has to be awake** to record. In System Settings, *Energy* (on a MacBook *Battery*, *Options*), turn on "Prevent automatic sleeping when the display is off". A closed MacBook sleeps anyway.

| | |
|---|---|
| Recordings | `~/Movies/Fibre Recorder` |
| Settings, database, backups | `~/Library/Application Support/Fibre Recorder` |
| Log | `$(brew --prefix)/var/log/fibre-recorder.log` |

Change the settings in `fibre-recorder.toml` (see [Configuration](configuration.md)), then run `brew services restart fibre-recorder`.

**Updating:** `brew upgrade fibre-recorder`, then `brew services restart fibre-recorder`.

## Without Homebrew

Download the macOS archive from the [releases](https://github.com/ralph/fibre-recorder/releases). It runs on Apple silicon and Intel. `ffmpeg` and `ffprobe` have to be in the `PATH`. Start it with `./fibre-recorder serve`.
