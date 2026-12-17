# Backup

Back up the data folder (`config` in Docker) with whatever you have: Hyper Backup, Time Machine, rsync. It's small. It has your settings, the admin token, and in `backups` a copy of the recorder's memory for each of the last seven days: the database (`fibre-recorder-….db`) and the event log (`fibre-recorder-….events`), always as a pair with the same time. These copies are consistent. The database and the `events` folder themselves may not be if they're copied while the recorder runs, which is why the copies exist.

For a copy right now:

```bash
docker exec fibre-recorder fibre-recorder backup
```

## Every day, with Docker

If nothing of yours backs up the data folder, `backup.sh` can. It comes with every release, next to `compose.yaml`; put it into the same folder. It makes a snapshot, then packs `compose.yaml` and the data folder, with that snapshot instead of the database and the event log, into an archive with the date in its name, in a folder of your choice, and keeps the newest 14 there:

```bash
sh backup.sh /volume1/docker/fibre-recorder-backups      # a second number keeps that many
```

Run it once a day as a scheduled task, as root: on a Synology in the *Task Scheduler* (*Create*, *Scheduled Task*, *User-defined script*), e.g. at 4:00, before the [update](docker.md#updates). Elsewhere, a line in root's crontab: `0 4 * * * sh /opt/fibre-recorder/backup.sh /srv/backups/fibre-recorder`.

Put that folder on another disk, or into Hyper Backup, or wherever your own backup reaches: on the same disk it doesn't help when the disk fails. The archives are root's, and only root can read them.

Keep the backup private. It has the addresses of your playlists, which often contain a password, and the admin token.

The recordings are ordinary files. If you want to keep them, back them up as well.

## Restoring

1. Stop the recorder: `docker compose stop` in the folder with `compose.yaml`.
2. Put a copy back, by the name of its `.db` file in `backups`. Its event log comes along:

   ```bash
   docker compose run --rm fibre-recorder restore fibre-recorder-20261217T030000Z.db
   ```

   Without Docker: `fibre-recorder restore …`, as the user the recorder runs as (on Linux `sudo -u fibre-recorder fibre-recorder restore …`).
3. Start the recorder: `docker compose up -d`.

Recordings made after that copy are still there as files, but the recorder doesn't know them any more. If the restore fails, everything stays as it was. If it was interrupted, say by a power cut, the next one says so: what was there before is in `fibre-recorder.db.old` and `events.old` in the data folder.

**From an archive of `backup.sh`:** it has `compose.yaml` and the data folder, with one copy instead of the database and the event log. Stop the recorder, unpack the archive in the folder with `compose.yaml` (`tar -xzf fibre-recorder-….tar.gz`), give the data folder back to the user the recorder runs as (`chown -R 1026:100 config`, with your numbers), then go on with step 2, with the copy from the archive.

## Updates

Before a new version changes the database, it puts a copy into `backups` (`pre-migration-….db`). An older version refuses a newer database. To go back, restore that copy with the new version (step 2 above, with its name) and start the old one. The event log stays as it is.

## Moving to another computer

Stop the recorder, copy both folders, and start it there. Don't run both copies: they have the same identity, and apps would mix them up.
