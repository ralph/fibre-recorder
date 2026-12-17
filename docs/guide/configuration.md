# Configuration

There are three places for settings. A later one wins:

1. The file `fibre-recorder.toml` in the data folder. The first start writes it with all settings and their defaults; remove the `# ` at the start of a line to change one.
2. Environment variables: handy for Docker.
3. `--set`, e.g. `fibre-recorder serve --set recording.max_concurrent=3`.

Restart the recorder afterwards. Sending it `SIGHUP` also works for everything except `listen`, `exposure`, `admin_token_file` and the sections `[paths]` and `[tls]`. A setting that doesn't exist or has a wrong value stops the start, and the log says which.

Times are written like `90s`, `15m` or `12h`, sizes like `500MB` or `2GB`. Lists in environment variables are separated by commas. In the file, what comes before the dot is the section: `max_concurrent` below `[recording]`.

## General

| Setting | Environment variable | Default | |
|---|---|---|---|
| `listen` | `FIBRE_RECORDER_LISTEN` | `":8080"` | Port, or address and port. |
| `name` | `FIBRE_RECORDER_NAME` | `""` | What apps call the recorder. Empty: the computer's name. |
| `exposure` | `FIBRE_RECORDER_EXPOSURE` | `"lan"` | `"lan"` refuses requests from the internet. `"internet"`: see [Access from the internet](internet.md). |
| `public_url` | `FIBRE_RECORDER_PUBLIC_URL` | `""` | The address on the internet, which apps use when they aren't at home. |
| `trusted_proxies` | `FIBRE_RECORDER_TRUSTED_PROXIES` | `[]` | Reverse proxies, as networks: `["127.0.0.1/32"]`. |
| `admin_token_file` | `FIBRE_RECORDER_ADMIN_TOKEN_FILE` | `""` | A file with your own admin token, e.g. a Docker secret. Empty: `admin-token` in the data folder, made at the first start. |
| `paths.data` | `FIBRE_RECORDER_PATHS_DATA` | `"/config"` | Settings, database, event log, backups. On a Mac: `~/Library/Application Support/Fibre Recorder`. |
| `paths.recordings` | `FIBRE_RECORDER_PATHS_RECORDINGS` | `"/recordings"` | On a Mac: `~/Movies/Fibre Recorder`. |

## Recording

| Setting | Environment variable | Default | |
|---|---|---|---|
| `recording.max_concurrent` | `FIBRE_RECORDER_RECORDING_MAX_CONCURRENT` | `2` | Recordings at the same time. Your provider may allow fewer. |
| `recording.padding_before` | `FIBRE_RECORDER_RECORDING_PADDING_BEFORE` | `"2m"` | Start this much earlier than the guide says. |
| `recording.padding_after` | `FIBRE_RECORDER_RECORDING_PADDING_AFTER` | `"10m"` | Go on for this long after the end. |
| `recording.max_duration` | `FIBRE_RECORDER_RECORDING_MAX_DURATION` | `"12h"` | No recording is longer. |
| `recording.now_without_guide` | `FIBRE_RECORDER_RECORDING_NOW_WITHOUT_GUIDE` | `"1h"` | How long "record now" records if the guide has nothing. |
| `recording.gap_tolerance` | `FIBRE_RECORDER_RECORDING_GAP_TOLERANCE` | `"10s"` | If more than this is missing, the recording counts as partial. |
| `recording.disk_reserve` | `FIBRE_RECORDER_RECORDING_DISK_RESERVE` | `"2GB"` | Recording stops when less space than this is left. |
| `recording.separate` | `FIBRE_RECORDER_RECORDING_SEPARATE` | `false` | `false`: one collection for all. Everybody who pairs sees, plays and deletes all recordings. `true`: everybody has only their own. You can change it at any time. |

## Sources and guide

| Setting | Environment variable | Default | |
|---|---|---|---|
| `sources.allow_private` | `FIBRE_RECORDER_SOURCES_ALLOW_PRIVATE` | `true` | Playlists and streams may come from your own network. |
| `sources.max_height` | `FIBRE_RECORDER_SOURCES_MAX_HEIGHT` | `1080` | If a channel has several qualities: the best one up to this picture height. `0`: no limit. |
| `refresh.playlists` | `FIBRE_RECORDER_REFRESH_PLAYLISTS` | `"24h"` | How often playlists are loaded. |
| `refresh.guide` | `FIBRE_RECORDER_REFRESH_GUIDE` | `"6h"` | How often the guide is loaded. |
| `refresh.guide_min` | `FIBRE_RECORDER_REFRESH_GUIDE_MIN` | `"15m"` | Around a recording it's loaded more often, but not more than this. |

## Other

| Setting | Environment variable | Default | |
|---|---|---|---|
| `tls.cert_file` | `FIBRE_RECORDER_TLS_CERT_FILE` | `""` | Your own certificate, for https without a proxy. Restart after renewing it. |
| `tls.key_file` | `FIBRE_RECORDER_TLS_KEY_FILE` | `""` | Its key. |
| `transcode.video` | `FIBRE_RECORDER_TRANSCODE_VIDEO` | `"off"` | For a later version. |
| `backup.keep` | `FIBRE_RECORDER_BACKUP_KEEP` | `7` | Daily snapshots of the database and the event log to keep. `0`: none are made, and those from `fibre-recorder backup` (and so from `backup.sh`) are never deleted. |
| `storage.sync` | `FIBRE_RECORDER_STORAGE_SYNC` | `"always"` | When what happens to recordings and devices is surely written to disk: after each change (some 50 ms each on hard disks, a few times a day). Or every so often, e.g. `"2m"`: then a power cut may lose what happened last, such as a booking or a device you signed out, which then works again, and the disks are written every 2 minutes even when nothing happens, so they never sleep. Takes effect after a restart. |

`FIBRE_RECORDER_CONFIG` or `--config` is the path of the settings file, if it isn't in the data folder.

In Docker, don't use `--set` for the port or the certificate: the container's health check doesn't know about it.
