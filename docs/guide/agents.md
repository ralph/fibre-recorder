# Installing with an AI agent

This page is for AI agents that install Fibre Recorder for somebody, for example after "install Fibre Recorder on my Synology". It's a runbook: do the steps in order, and don't skip the checks. People can read it too; [Docker](docker.md) is the same in short.

What you'll set up: the recorder as a Docker Compose project, a scheduled task that updates it at night when it isn't recording, and one that backs up its settings. At the end, the person pairs Fibre Tuner with a code.

## Rules

- **Never type the person's passwords**, and never ask for them in the chat. Where a sign-in or `sudo` wants one, the person types it themselves ([A shell](#2-a-shell)).
- **Ask everything at once, at the start** ([Ask](#4-ask)), then work without asking again, unless a check fails.
- **Show what you'll do before anything that changes the system**, as one list, and start when the person agrees.
- **Don't change what's there:** no other containers, no firewall or router settings, no system packages, no DSM settings. Tell the person what to change, and where.
- **On a Synology, don't edit `/etc/crontab`** or anything else under `/etc`. DSM overwrites it. Scheduled tasks go into DSM's Task Scheduler.
- **Keep the security lines in `compose.yaml`** (`read_only`, `cap_drop`, `security_opt`, `user`). Never run the container as root, and never forward a router port to it. For access from outside, see [Access from the internet](internet.md), with the person.
- **Keep the admin token and backups private.** Don't print `config/admin-token`, and don't paste it into the chat.
- If a step fails and [If something fails](#if-something-fails) doesn't help, stop and tell the person what you saw. Don't try things at random.

`OWNER` in the addresses on this page is the owner of the repository you're reading this in.

## 1. Where

Fibre Recorder runs in Docker on 64-bit Intel or ARM: Synology and other NAS, Linux, a Raspberry Pi with a 64-bit system. On a Mac, use the [Mac version](mac.md) instead; on Linux without Docker, see [Linux](linux.md).

Most NAS are reached over SSH. On a Synology, SSH is off until the person turns it on: *Control Panel*, *Terminal & SNMP*, *Enable SSH service*. Only users in the *administrators* group may sign in, with their DSM password. A key instead of the password needs DSM's *User Home* service; whether to turn that on is the person's choice.

## 2. A shell

Everything below runs as root on the machine the recorder will run on. Docker needs it, and on a Synology there's no other way.

The best way: a terminal that both of you can use. The person signs in there (`ssh name@nas`), runs `sudo -i`, and types their password themselves. Then you run the commands in that shell. If your tools can't share a terminal with the person, give them each block to paste and ask for what it prints.

On a Synology, `docker` is in `/usr/local/bin`, which a command sent with `ssh nas 'command'` doesn't have in its path; the shell of `sudo -i` has it. If `docker` isn't found, `export PATH=$PATH:/usr/local/bin`.

In that root shell, `id "$SUDO_USER"` prints the person's own user, e.g. `uid=1026(anna) gid=100(users) groups=100(users),101(administrators)` on a Synology. Note `1026:100`: the recorder runs as that user, never as root. Note the other groups as well, here `101`: the recorder gets them too, so that it may write wherever the person may. On a Synology that matters: a shared folder's permissions in DSM are given to groups such as *administrators*, and may even forbid `users`, so with `1026:100` alone the recorder can't write to `video` although the person can. If `$SUDO_USER` is empty because the person signs in as root directly, ask for their user name and run `id` with it.

## 3. Check

| Check | Command | Good | Otherwise |
|---|---|---|---|
| A Synology? | `test -f /etc/synoinfo.conf && echo Synology` | `Synology`: follow the Synology parts below | Nothing: any other Linux |
| Docker | `docker version --format '{{.Server.Version}} {{.Server.Arch}}'` | Version 20.10 or later; `amd64` or `arm64` | No Docker: on a Synology, the person installs *Container Manager* in the Package Center (DSM 7.4 or later; it isn't there for every model). Elsewhere, Docker Engine from docs.docker.com, as the person agrees. Another processor: it doesn't run there. Stop. |
| Compose | `docker compose version` | 2.20 or later, as DSM 7.4 has it. The older `docker-compose` doesn't count. | On a Synology, update DSM and Container Manager. Elsewhere, Docker's own packages have it (`docker-compose-plugin`); a distribution's own Docker may lack it. Stop. |
| The port | `{ ss -ltn 2>/dev/null \|\| netstat -ltn; } \| grep -c ':8080 '` | `0` | Another program has it: choose another port (8081, 8090, …) and check that one. |
| Released? | `curl -fsSL -o /dev/null -w '%{http_code}\n' https://github.com/OWNER/fibre-recorder/releases/latest/download/compose.yaml` | `200` | There is no release yet. Stop and tell the person. |
| Already there? | `docker ps -a --filter name=^fibre-recorder$ --format '{{.Status}}'` | Nothing | It's installed: see [Updates](docker.md#updates). Don't install it a second time. |

## 4. Ask

Ask in one message, and propose an answer for each:

1. **Where should the recordings go?** They can get large: several GB an hour in HD. On a Synology it must be inside a shared folder that the person sees in File Station, e.g. `/volume1/video/Fibre Recorder`. List the shared folders with `ls -d /volume*/*/ | grep -v '@'`; propose `video` if it's there, otherwise ask which one. Never make a new folder right under `/volume1`: that isn't a shared folder, and File Station doesn't show it.
2. **The time zone**, as in `Europe/Berlin`. Propose the machine's own: `readlink /etc/localtime`, the part after `zoneinfo/` (on DSM 7.4 too), or `timedatectl show -p Timezone --value`.
3. **A name** for the recorder, as Fibre Tuner shows it. Proposal: none, and the app shows the machine's name.
4. **Automatic updates** at night: yes or no. Proposal: yes.
5. **Where should the daily backup of the settings go?** It's small. Proposal on a Synology: `/volume1/docker/fibre-recorder-backups`, and the person adds that folder to Hyper Backup, if they use it. Elsewhere: a folder on another disk, or one their own backup covers.

## 5. Install

Set what you found and what the person said, in the root shell:

```bash
PROJECT=/volume1/docker/fibre-recorder            # elsewhere: /opt/fibre-recorder
RECORDINGS="/volume1/video/Fibre Recorder"
BACKUPS=/volume1/docker/fibre-recorder-backups    # elsewhere e.g. /srv/backups/fibre-recorder
IDS=1026:100                                      # from A shell
EXTRA_GROUPS="101"                                # from A shell, the other groups; "" if none
TZONE=Europe/Berlin
PORT=8080
```

On a Synology, `PROJECT` is in the shared folder `docker`, which comes with Container Manager; on another volume, use that one.

The folders. A recordings folder that exists already keeps its owner; check that the person's user may write to it.

```bash
mkdir -p "$PROJECT/config" && chown "$IDS" "$PROJECT/config"
[ -d "$RECORDINGS" ] || { mkdir -p "$RECORDINGS" && chown "$IDS" "$RECORDINGS"; }
```

`compose.yaml` and the scripts, from the newest release:

```bash
cd "$PROJECT"
for f in compose.yaml update.sh backup.sh; do curl -fsSLO "https://github.com/OWNER/fibre-recorder/releases/latest/download/$f"; done
esc() { printf '%s' "$1" | sed 's/[&|\\]/\\&/g'; }   # for names like "TV & Films"
sed -i -e "s|user: \"1000:1000\"|user: \"$IDS\"|" \
  -e "s|- ./recordings:/recordings|- \"$(esc "$RECORDINGS"):/recordings\"|" \
  -e "s|TZ: Europe/Berlin|TZ: $TZONE|" \
  -e "s|FIBRE_RECORDER_LISTEN: \":8080\"|FIBRE_RECORDER_LISTEN: \":$PORT\"|" compose.yaml
[ -z "$EXTRA_GROUPS" ] || sed -i "s|# group_add: \[\"101\"\]|group_add: [$(echo $EXTRA_GROUPS | sed 's/[0-9][0-9]*/"&"/g; s/ /, /g')]|" compose.yaml
```

A folder name with `"` in it doesn't work in `compose.yaml`: choose another one.

With automatic updates, the image needs a tag that moves on: the release names its own version, which never changes. Until version 1.0 that's `latest`; from then on the major version, as in `:1`, so that a new major version waits for the person:

```bash
sed -i 's|\(image: [^ ]*\):[^ ]*|\1:latest|' compose.yaml
```

With a name (without `"`): `NAME="Living room"`, then `sed -i "s|# FIBRE_RECORDER_NAME: \"Living room\"|FIBRE_RECORDER_NAME: \"$(esc "$NAME")\"|" compose.yaml`.

Then check what's there. The second command prints nothing if the file is fine:

```bash
grep -nE 'image:|user:|group_add|:/config|:/recordings|TZ:|LISTEN|NAME' compose.yaml
docker compose config --quiet
```

Keep `network_mode: host`, unless the TV source (e.g. TVHeadend) runs on the same machine: then see [Without the host's network](docker.md#without-the-hosts-network).

## 6. Start and check

```bash
docker compose up -d
docker inspect --format '{{.State.Health.Status}}' fibre-recorder
curl -s "http://127.0.0.1:$PORT/healthz"
```

Repeat the second command until it says `healthy` (`starting` means wait). Docker 25 and later checks every two seconds at first; older versions, as on DSM 7.4, check after a minute for the first time, so allow three minutes. Don't use `docker compose up --wait`: some versions wait for ever. The third one says `{"status":"ok"}`. If not, see [If something fails](#if-something-fails).

Later, to apply a change to `compose.yaml` on a Synology while the recorder runs: check that `docker exec fibre-recorder fibre-recorder busy` says `idle` (otherwise wait, or ask the person), then run the four lines from [docker.md](docker.md#synology-the-email-stopped-unexpectedly), which stop it through Container Manager, apply the change, and tell Container Manager the new container. Otherwise Container Manager emails the person that it "stopped unexpectedly", and from then on doesn't see a crash.

On a Synology with the firewall on (*Control Panel*, *Security*, *Firewall*), the person allows TCP on the port and UDP 5353 (Bonjour) for the local network. Without that, the app doesn't find the recorder.

## 7. Scheduled tasks

Backup at 4:00, update at 4:30. Both print a line about what they did. `update.sh` doesn't install anything while the recorder records, is finishing a recording, or is about to start one within 15 minutes; it tries again the next night. Before it installs, it makes a snapshot of the database; if the new version doesn't start, it goes back to the old one, and its log says what to do if that doesn't start either.

Run both once now. The first one prints the archive it made, the second `up to date`:

```bash
sh "$PROJECT/backup.sh" "$BACKUPS"
sh "$PROJECT/update.sh"
```

The archives are root's and only root can read them, as they hold the admin token. Hyper Backup and other backup programs can.

**On a Synology**, in DSM: *Control Panel*, *Task Scheduler*, *Create*, *Scheduled Task*, *User-defined script*. If you can't use DSM yourself, give the person these values:

| | Backup | Update |
|---|---|---|
| *General*: Task | `Fibre Recorder backup` | `Fibre Recorder update` |
| *General*: User | `root` | `root` |
| *Schedule* | Daily, 04:00 | Daily, 04:30 |
| *Task Settings*: Run command | `sh /volume1/docker/fibre-recorder/backup.sh /volume1/docker/fibre-recorder-backups` | `sh /volume1/docker/fibre-recorder/update.sh` |
| *Task Settings*: Notification | If DSM sends email: send run details by email, only when the script terminates abnormally | the same |

With your paths. **Elsewhere**, a file `/etc/cron.d/fibre-recorder` that belongs to root and ends with a newline:

```
0 4 * * * root sh /opt/fibre-recorder/backup.sh /srv/backups/fibre-recorder >>/var/log/fibre-recorder.log 2>&1
30 4 * * * root sh /opt/fibre-recorder/update.sh >>/var/log/fibre-recorder.log 2>&1
```

Without automatic updates, leave out the update task; the person updates as in [Updates](docker.md#updates).

## 8. Pair

Pairing codes last five minutes and work once. So ask the person to open Fibre Tuner first, then:

```bash
docker exec fibre-recorder fibre-recorder pair
```

Give them the six digits. Fibre Tuner finds the recorder by itself; if not, they enter the address, e.g. `192.168.1.5:8080` (`ip -4 -o addr show scope global` lists the machine's addresses: take the one in the home network, e.g. `192.168.…`, not those of `docker…` or `169.254.…`). Others in the household pair their own app later in the same way, each with a code of their own.

Playlists are added in Fibre Tuner, or as in [Without an app](api.md).

## 9. Tell the person

In a few lines:

- that it runs, at which address and port,
- where the recordings go, and where the settings are (`config` in the project folder),
- the scheduled tasks, and where the backups are,
- that `config` and the backups contain the admin token and the playlists' addresses, so they stay private,
- that changes go into `compose.yaml` (Container Manager may show the project, but don't change it there),
- how to get a new pairing code: the command from [Pair](#8-pair).

## If something fails

| What you see | Why | What to do |
|---|---|---|
| The container starts again and again; the log has `permission denied` and two numbers | The folders belong to another user than `user:` says | Check with `ls -ln`; fix `user:` or the owner of the folders, then `docker compose up -d`. On a Synology, shared folders also have permissions in DSM (*Control Panel*, *Shared Folder*), often given to groups: check that `group_add:` has the person's other groups (see [A shell](#2-a-shell)). Don't change the folder's permissions and don't run the recorder as root. |
| `address already in use` | Another program has the port | Another port, in `FIBRE_RECORDER_LISTEN`. |
| `unauthorized` or `denied` when the image is pulled | The image isn't public yet | Stop and tell the person. |
| `no matching manifest` | A 32-bit system (e.g. Raspberry Pi OS 32-bit) | It doesn't run there. |
| `healthy` and `ok`, but the app doesn't find it | Firewall, or another network (guest Wi-Fi, VLAN) | The person checks the firewall; or enter the address in the app. |
| `update.sh` says `busy, next time` every night | Something records at 4:30 every night | Move the update task to another time. |
| An email from the Synology: "Container fibre-recorder … stopped unexpectedly" | Container Manager reports every stop it didn't make itself, also a clean one by Compose ([more](docker.md#synology-the-email-stopped-unexpectedly)) | Harmless if the recorder runs; next time stop it through Container Manager first. If it doesn't run, look at the log. |
| `update.sh` says `it's stopped` | The container doesn't run, or restarts again and again | Look at the log; the script doesn't update a recorder that isn't running. |

The log: `docker logs --tail 100 fibre-recorder`. It never contains tokens or the playlists' addresses, so you can read it.
