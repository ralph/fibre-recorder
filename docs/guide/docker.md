# Docker (NAS, Linux, Raspberry Pi)

Works on 64-bit Intel and ARM. A Raspberry Pi needs a 64-bit system. On a Mac, use the [native version](mac.md) instead.

An AI agent can do all of this for you, with [its own guide](agents.md).

## Synology (DSM 7.4 or later)

1. **Folders.** In File Station, make `docker/fibre-recorder/config` and a folder for the recordings, e.g. `Fibre Recorder` in the shared folder `video`.
2. **Your user's numbers.** Sign in over SSH and run `id`. It prints something like `uid=1026(anna) gid=100(users) groups=100(users),101(administrators)`: that's `1026:100`, and `101` is another group. The recorder needs the other groups as well, as DSM gives the permissions of shared folders to groups.
3. **The project.** Open Container Manager, *Project*, *Create*. Choose `docker/fibre-recorder` as the path, *Create docker-compose.yml*, and paste [`compose.yaml`](../../compose.yaml). Change:
   - `user:` to your numbers, and `group_add:` to your other groups (remove the `#`),
   - the first volume to `/volume1/docker/fibre-recorder/config:/config`,
   - the second one to `"/volume1/video/Fibre Recorder:/recordings"`,
   - `TZ` to your time zone.
4. **Start** it. Then go on with [pairing](#pair-fibre-tuner).

If DSM's firewall is on, allow the port (8080, TCP) and Bonjour (5353, UDP) for your local network.

## Any other Linux

```bash
mkdir -p fibre-recorder/config fibre-recorder/recordings
cd fibre-recorder
curl -fLO https://github.com/ralph/fibre-recorder/releases/latest/download/compose.yaml
id   # if it isn't uid=1000 gid=1000, change "user:" in compose.yaml
docker compose up -d
docker compose logs
```

## Pair Fibre Tuner

The container's log has a pairing code. It's valid for five minutes and works once. For another one, run:

```bash
docker exec fibre-recorder fibre-recorder pair
```

Fibre Tuner finds the recorder by itself. If it doesn't, enter the address, e.g. `192.168.1.5:8080`. Paired once, it works on all your devices with the same iCloud account. Others in your household pair their own app, each with a name of their own. Their app asks to be let in and shows a number; type it in the app on one of your devices. A code from "add device" works as well. Everybody sees all recordings then, unless you set [`recording.separate`](configuration.md#recording).

## Settings

The first start writes `config/fibre-recorder.toml` with every setting and its default. Change it and restart the container. Or add the setting to `environment:` in `compose.yaml`. See [Configuration](configuration.md).

To use **another port**, change `FIBRE_RECORDER_LISTEN`.

## Without the host's network

`network_mode: host` gives the container the NAS's own network. Bonjour needs that, and the recorder sees who is really calling, which its [protection](security.md) relies on. There are reasons against it:

- Your TV source runs **on the same machine**, e.g. TVHeadend on the same NAS. The recorder never connects to its own computer.
- You don't want it.

Then replace `network_mode: host` with:

```yaml
    ports:
      - "0.0.0.0:8080:8080"                 # another port: change the one in the middle
```

Apps don't find the recorder by themselves then: enter the address. Don't leave out `0.0.0.0`: it keeps Docker from also accepting IPv6, where every request seems to come from your own network, even one from the internet. With rootless Docker that's the case for IPv4 too, so never forward a port of your router to it. Also set `FIBRE_RECORDER_NAME`, as the host name is only a number now.

## Updates

**Automatically:** `update.sh` comes with every release, next to `compose.yaml`. Put it into the same folder and run it once a day as a scheduled task, as root. It installs a new version only when nothing is being recorded and nothing starts within 15 minutes; otherwise it tries again next time. Without a new version, it changes nothing.

- **Synology:** *Control Panel*, *Task Scheduler*, *Create*, *Scheduled Task*, *User-defined script*. User `root`, daily at 4:30, and as the command `sh /volume1/docker/fibre-recorder/update.sh`. It stops the recorder through Container Manager, so no [email](#synology-the-email-stopped-unexpectedly) comes.
- **Elsewhere:** a line in root's crontab, e.g. `30 4 * * * sh /opt/fibre-recorder/update.sh`.

This needs a tag in `image:` that moves on: `latest`, or from version 1.0 on, the major version, as in `:1`. A new major version may need steps of its own, so with `:1` it waits for you.

**By hand:** change the version in `compose.yaml` (or keep `latest`), then:

```bash
docker compose pull
docker compose up -d
```

A running recording is interrupted for a few seconds and then goes on. See also [Backup](backup.md).

### Synology: the email "stopped unexpectedly"

Container Manager sends it for every stop it didn't make itself, also for a clean one when Compose replaces the container. `update.sh` stops the recorder through Container Manager first, so updates send none.

Container Manager also keeps the container's id, and doesn't follow when Compose replaces the container: then it can't stop or start it, and doesn't see it crash either. `update.sh` tells it the new id. To apply a change of your own to `compose.yaml`, run this instead of `docker compose up -d`, as root, in the folder with `compose.yaml`:

```bash
p=/var/packages/ContainerManager/etc/fibre-recorder.config
follow() { id=$(docker inspect -f '{{.Id}}' fibre-recorder) && sed -i "s/\"id\" *: *\"[0-9a-f]*\"/\"id\":\"$id\"/" "$p" && grep -q "\"id\":\"$id\"" "$p"; }
dsm() { /usr/syno/bin/synowebapi --exec api=SYNO.Docker.Container method="$1" version=1 name='"fibre-recorder"'; }
follow; dsm stop && docker compose up -d && follow && dsm start
```

It stops at the first step that fails.

The profile is Container Manager's own, and not documented: if it isn't there, Container Manager makes it at the next stop.

**Which version runs:** `update.sh` says it, or:

```bash
docker compose exec fibre-recorder fibre-recorder version
```

## If something is wrong

- **The container starts again and again.** Look at the log. Usually the two folders belong to another user than `user:` says. The log then has `permission denied` and the numbers. On a Synology, also check `group_add:`.
- **`address already in use`.** Another program has the port: see [Settings](#settings).
- **The app can't reach it, but the NAS can.** Check the NAS's firewall.
- **The disks never sleep.** Docker before version 25 writes to the disk after every health check, once a minute. Turn it off in `compose.yaml` with `healthcheck: { disable: true }`, next to `image:`. Other containers and the loading of the guide wake disks as well.
