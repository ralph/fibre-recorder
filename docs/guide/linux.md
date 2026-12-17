# Linux without Docker

Needs systemd and ffmpeg 9.1 or later (with `ffprobe`), for instance Debian 14 (forky). The ffmpeg of Debian 13 and Ubuntu 26.04 is too old: use [Docker](docker.md) there, which brings its own.

```bash
sudo apt install ffmpeg
tar -xzf fibre-recorder_*_linux_*.tar.gz     # from the releases page: amd64 or arm64
sudo install -m 755 fibre-recorder /usr/local/bin/
sudo useradd --system --home-dir /var/lib/fibre-recorder --shell /usr/sbin/nologin fibre-recorder
sudo install -d -o fibre-recorder -g fibre-recorder /srv/fibre-recorder
sudo install -m 644 fibre-recorder.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now fibre-recorder
journalctl -u fibre-recorder                 # has the pairing code
```

| | |
|---|---|
| Recordings | `/srv/fibre-recorder` |
| Settings, database, backups | `/var/lib/fibre-recorder` |

For another code, or a backup on demand:

```bash
sudo -u fibre-recorder FIBRE_RECORDER_PATHS_DATA=/var/lib/fibre-recorder fibre-recorder pair
```

Change the settings in `/var/lib/fibre-recorder/fibre-recorder.toml` (see [Configuration](configuration.md)), then run `sudo systemctl restart fibre-recorder`. For **another folder for the recordings**, make it, then run `sudo systemctl edit fibre-recorder` and enter the two lines below:

```bash
sudo install -d -o fibre-recorder -g fibre-recorder /mnt/tv
```

```ini
[Service]
Environment=FIBRE_RECORDER_PATHS_RECORDINGS=/mnt/tv
ReadWritePaths=/mnt/tv
```
