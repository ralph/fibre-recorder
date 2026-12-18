# Backup

Back up the data folder (`config` in Docker) with whatever you have: Hyper Backup, Time Machine, rsync. It's small. It has your settings, the admin token, and in `backups` a copy of the database for each of the last seven days. These copies are consistent. The database itself may not be if it's copied while the recorder runs, which is why they exist.

For a copy right now:

```bash
docker exec fibre-recorder fibre-recorder backup
```

## Every day, with Docker

If nothing of yours backs up the data folder, `backup.sh` can. It comes with every release, next to `compose.yaml`; put it into the same folder. It makes a snapshot, then packs `compose.yaml` and the data folder, with that snapshot instead of the database, into an archive with the date in its name, in a folder of your choice, and keeps the newest 14 there:

```bash
sh backup.sh /volume1/docker/fibre-recorder-backups      # a second number keeps that many
```

Run it once a day as a scheduled task, as root: on a Synology in the *Task Scheduler* (*Create*, *Scheduled Task*, *User-defined script*), e.g. at 4:00, before the [update](docker.md#updates). Elsewhere, a line in root's crontab: `0 4 * * * sh /opt/fibre-recorder/backup.sh /srv/backups/fibre-recorder`.

Put that folder on another disk, or into Hyper Backup, or wherever your own backup reaches: on the same disk it doesn't help when the disk fails. The archives are root's, and only root can read them.

Keep the backup private. It has the addresses of your playlists, which often contain a password, and the admin token.

The recordings are ordinary files. If you want to keep them, back them up as well.

## Restoring

1. Stop the recorder.
2. In the data folder, delete `fibre-recorder.db`, and `fibre-recorder.db-wal` and `fibre-recorder.db-shm` if they exist.
3. Copy a file from `backups` to `fibre-recorder.db`. It has to belong to the user the recorder runs as. On Linux without Docker, that's `sudo -u fibre-recorder cp …`.
4. Start the recorder.

Recordings made after that copy are still there as files, but the recorder doesn't know them any more.

**From an archive of `backup.sh`:** it has `compose.yaml` and the data folder, without the database itself. Stop the recorder, unpack the archive in the folder with `compose.yaml` (`tar -xzf fibre-recorder-….tar.gz`), give the data folder back to the user the recorder runs as (`chown -R 1026:100 config`, with your numbers), then go on with step 2, with the snapshot from the archive.

## Updates

Before a new version changes the database, it puts a copy into `backups`. An older version refuses a newer database. To go back, restore that copy and start the old version.

## Moving to another computer

Stop the recorder, copy both folders, and start it there. Don't run both copies: they have the same identity, and apps would mix them up.
