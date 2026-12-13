# Backup

Back up the data folder (`config` in Docker) with whatever you have: Hyper Backup, Time Machine, rsync. It's small. It has your settings, the admin token, and in `backups` a copy of the database for each of the last seven days. These copies are consistent. The database itself may not be if it's copied while the recorder runs, which is why they exist.

For a copy right now:

```bash
docker exec fibre-recorder fibre-recorder backup
```

Keep the backup private. It has the addresses of your playlists, which often contain a password, and the admin token.

The recordings are ordinary files. If you want to keep them, back them up as well.

## Restoring

1. Stop the recorder.
2. In the data folder, delete `fibre-recorder.db`, and `fibre-recorder.db-wal` and `fibre-recorder.db-shm` if they exist.
3. Copy a file from `backups` to `fibre-recorder.db`. It has to belong to the user the recorder runs as. On Linux without Docker, that's `sudo -u fibre-recorder cp …`.
4. Start the recorder.

Recordings made after that copy are still there as files, but the recorder doesn't know them any more.

## Updates

Before a new version changes the database, it puts a copy into `backups`. An older version refuses a newer database. To go back, restore that copy and start the old version.

## Moving to another computer

Stop the recorder, copy both folders, and start it there. Don't run both copies: they have the same identity, and apps would mix them up.
