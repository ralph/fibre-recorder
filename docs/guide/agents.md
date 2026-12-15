# Installing with an AI agent

This page is for AI agents that install Fibre Recorder for somebody, for example after "install Fibre Recorder on my Synology". It's a runbook: do the steps in order, and don't skip the checks. People can read it too; [Docker](docker.md) is the same in short.

What you'll set up: the recorder as a Docker Compose project, a scheduled task that updates it at night when it isn't recording, and one that backs up its settings. At the end, the person pairs Fibre Tuner with a code.

## Rules

- **Never type the person's passwords**, and never ask for them in the chat. Where `sudo` or a sign-in wants one, the person types it themselves, in a terminal they can see. If that isn't possible where you run commands, give them the commands as one block to paste.
- **Ask everything at once, at the start** ([Ask](#3-ask)), then work without asking again, unless a check fails.
- **Don't change what's there:** no other containers, no firewall or router settings, no system packages, no DSM settings. Tell the person what to change, and where.
- **On a Synology, don't edit `/etc/crontab`** or anything else under `/etc`. DSM overwrites it. Scheduled tasks go into DSM's Task Scheduler.
- **Keep the security lines in `compose.yaml`** (`read_only`, `cap_drop`, `security_opt`, `user`). Never run the container as root, and never forward a router port to it. For access from outside, see [Access from the internet](internet.md), with the person.
- **Show what you'll do before anything that changes the system**, as one list, and start when the person agrees.
- **Keep the admin token and backups private.** Don't print `config/admin-token`, and don't paste it into the chat.
- If a step fails and [If something fails](#if-something-fails) doesn't help, stop and tell the person what you saw. Don't try things at random.

`OWNER` in the addresses on this page is the owner of the repository you're reading this in.

## 1. Find out where

Fibre Recorder runs in Docker on 64-bit Intel or ARM: Synology and other NAS, Linux, a Raspberry Pi with a 64-bit system. On a Mac, use the [Mac version](mac.md) instead; on Linux without Docker, see [Linux](linux.md).

Most NAS are reached over SSH. On a Synology, SSH is off until the person turns it on: *Control Panel*, *Terminal & SNMP*, *Enable SSH service*. Only users in the *administrators* group may sign in.

## 2. Check

Run these on the machine the recorder will run on. Docker needs root there unless the user is in the group `docker`; on a Synology, always use `sudo`.

| Check | Command | Good | Otherwise |
|---|---|---|---|
| A Synology? | `test -f /etc/synoinfo.conf && echo Synology` | `Synology`: follow the Synology parts below | Nothing: any other Linux |
| Docker | `sudo docker version --format '{{.Server.Version}} {{.Server.Arch}}'` | Version 20.10 or later; `amd64` or `arm64` | No Docker: on a Synology, the person installs *Container Manager* in the Package Center (DSM 7.2 or later; it isn't there for every model). Elsewhere, Docker Engine from docs.docker.com. Another processor: it doesn't run there. Stop. |
| Compose | `sudo docker compose version`, else `sudo docker-compose version` | Version 2 or later. Use whichever works from now on; this page writes `docker compose` | Without version 2: on a Synology, update Container Manager; elsewhere, install the plugin `docker-compose-plugin`. |
| The port | `sudo ss -ltn 2>/dev/null \| grep -c ':8080 '`, or `netstat -ltn` instead of `ss` | `0` | Another program has it: choose another port (8081, 8090, …) and check that one. |
| Released? | `curl -fsSL -o /dev/null -w '%{http_code}\n' https://github.com/OWNER/fibre-recorder/releases/latest/download/compose.yaml` | `200` | There is no release yet. Stop and tell the person. |
| Already there? | `sudo docker ps -a --filter name=^fibre-recorder$ --format '{{.Status}}'` | Nothing | It's installed: see [Updates](docker.md#updates). Don't install it a second time. |

Note the user's numbers: `id -u` and `id -g` as the user who will own the folders, **not as root**. On a Synology that's the user you signed in with, e.g. `1026` and `100`.

## 3. Ask

Ask in one message, and propose an answer for each:

1. **Where should the recordings go?** They can get large: several GB an hour in HD. On a Synology it must be inside a shared folder that the person sees in File Station, e.g. `/volume1/video/Fibre Recorder`. List the shared folders with `ls -d /volume*/*/ | grep -v '@'` and propose `video` if it's there. Never make a new folder right under `/volume1`: that isn't a shared folder, and File Station doesn't show it.
2. **The time zone**, as in `Europe/Berlin`. Propose the one of your own computer (`readlink /etc/localtime`, the part after `zoneinfo/`) if it runs where the person is.
3. **A name** for the recorder, as Fibre Tuner shows it. Proposal: leave it empty, and the app shows the machine's name.
4. **Automatic updates** at night: yes or no. Proposal: yes.
5. **Where should the daily backup of the settings go?** It's small. Proposal on a Synology: `/volume1/docker/fibre-recorder-backups`, and the person adds that folder to Hyper Backup, if they use it. Elsewhere: a folder on another disk, or one their own backup covers.

## 4. Folders

The project folder holds `compose.yaml`, the scripts and the folder `config`. On a Synology: `/volume1/docker/fibre-recorder` (the shared folder `docker` comes with Container Manager; on another volume, use that one). Elsewhere: `/opt/fibre-recorder`.

As the user from [Check](#2-check), not as root:

```bash
mkdir -p /volume1/docker/fibre-recorder/config "/volume1/video/Fibre Recorder"
```

Elsewhere, make them with `sudo mkdir -p` and give them to the user: `sudo chown UID:GID /opt/fibre-recorder/config RECORDINGS`.

## 5. compose.yaml and the scripts

```bash
cd /volume1/docker/fibre-recorder
for f in compose.yaml update.sh backup.sh; do curl -fsSLO "https://github.com/OWNER/fibre-recorder/releases/latest/download/$f"; done
```

In `compose.yaml`, change only these lines:

| Line | To |
|---|---|
| `user: "1000:1000"` | The numbers from [Check](#2-check), e.g. `user: "1026:100"` |
| `- ./config:/config` | Leave it: `config` is next to `compose.yaml`. |
| `- ./recordings:/recordings` | The folder for the recordings, with quotes because of spaces: `- "/volume1/video/Fibre Recorder:/recordings"` |
| `TZ: Europe/Berlin` | The time zone |
| `FIBRE_RECORDER_LISTEN: ":8080"` | Only if the port is another one: `":8090"` |
| `# FIBRE_RECORDER_NAME: …` | Only with a name: remove `# ` and set it |
| `image:` | Leave it: `latest` with automatic updates. Without them, the version from the file is fine too. |

Then check the file. It prints nothing if it's fine:

```bash
sudo docker compose config --quiet
```

Keep `network_mode: host`, unless the TV source (e.g. TVHeadend) runs on the same machine: then see [Without the host's network](docker.md#without-the-hosts-network).

## 6. Start and check

```bash
sudo docker compose up -d
sudo docker inspect --format '{{.State.Health.Status}}' fibre-recorder
curl -s http://127.0.0.1:8080/healthz
```

Repeat the second command until it says `healthy` (a few seconds, at most two minutes). The third one says `{"status":"ok"}`. If not, see [If something fails](#if-something-fails).

On a Synology with the firewall on (*Control Panel*, *Security*, *Firewall*), the person allows TCP on the port and UDP 5353 (Bonjour) for the local network. Without that, the app doesn't find the recorder.

## 7. Scheduled tasks

Backup at 4:00, update at 4:30. Both write a line about what they did. `update.sh` doesn't install anything while the recorder records, is finishing a recording, or is about to start one within 15 minutes; it tries again the next night.

**On a Synology**, in DSM: *Control Panel*, *Task Scheduler*, *Create*, *Scheduled Task*, *User-defined script*. If you can't use DSM yourself, give the person these values:

| | Backup | Update |
|---|---|---|
| *General*: Task | `Fibre Recorder backup` | `Fibre Recorder update` |
| *General*: User | `root` | `root` |
| *Schedule* | Daily, 04:00 | Daily, 04:30 |
| *Task Settings*: Run command | `sh /volume1/docker/fibre-recorder/backup.sh /volume1/docker/fibre-recorder-backups` | `sh /volume1/docker/fibre-recorder/update.sh` |
| *Task Settings*: Notification | If DSM sends email: send run details by email, only when the script terminates abnormally | the same |

Then the person selects each task and clicks *Run* once, and you check the result: an archive in the backup folder, and `sudo docker logs fibre-recorder` without errors.

**Elsewhere**, as root, a file `/etc/cron.d/fibre-recorder` (the paths are yours):

```
0 4 * * * root sh /opt/fibre-recorder/backup.sh /srv/backups/fibre-recorder >>/var/log/fibre-recorder.log 2>&1
30 4 * * * root sh /opt/fibre-recorder/update.sh >>/var/log/fibre-recorder.log 2>&1
```

The file must end with a newline and belong to root. Run both commands once by hand to see that they work.

Without automatic updates, leave out the update task; the person updates as in [Updates](docker.md#updates).

## 8. Pair

Pairing codes last five minutes and work once. So ask the person to open Fibre Tuner first, then:

```bash
sudo docker exec fibre-recorder fibre-recorder pair
```

Give them the six digits. Fibre Tuner finds the recorder by itself; if not, they enter the address, e.g. `192.168.1.5:8080` (`ip -4 -o addr show scope global` shows the machine's address). Others in the household pair their own app later in the same way, each with a code of their own.

Playlists are added in Fibre Tuner, or as in [Without an app](api.md).

## 9. Tell the person

In a few lines:

- that it runs, at which address and port,
- where the recordings go, and where the settings are (`config` in the project folder),
- the scheduled tasks, and that they find the backups in the folder they chose,
- that `config` and the backups contain the admin token and the playlists' addresses, so they stay private,
- how to get a new pairing code: the command from [Pair](#8-pair).

## If something fails

| What you see | Why | What to do |
|---|---|---|
| The container starts again and again; the log has `permission denied` and two numbers | The folders belong to another user than `user:` says | Check with `ls -ln`; fix `user:` or the owner of the folders. Then `sudo docker compose up -d`. |
| `address already in use` | Another program has the port | Another port, in `FIBRE_RECORDER_LISTEN`. |
| `unauthorized` or `denied` when the image is pulled | The image isn't public yet | Stop and tell the person. |
| `no matching manifest` | A 32-bit system (e.g. Raspberry Pi OS 32-bit) | It doesn't run there. |
| `healthy` and `ok`, but the app doesn't find it | Firewall, or another network (guest Wi-Fi, VLAN) | The person checks the firewall; or enter the address in the app. |
| `docker: command not found` in a scheduled task | It ran without Docker in its path, or as a user without Docker | The scripts set their own path; run them with `sh` as root, as above. |
| `update.sh` says `busy, next time` every night | Something records at 4:30 every night | Move the update task to another time. |

The log: `sudo docker logs --tail 100 fibre-recorder`. It never contains tokens or the playlists' addresses, so you can read it.
