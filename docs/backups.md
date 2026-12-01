# Backups before image updates

The CoreScope image ships two scripts for safe, consistent backups of the
SQLite database and `config.json`:

| Script (in the image) | Purpose |
|---|---|
| `/app/scripts/pre-update-backup.sh` | Take a backup. Designed as a Watchtower `pre-update` hook, also runnable by hand. |
| `/app/scripts/restore-backup.sh` | List backups, or restore one. |

Both run **inside the container**. Never open `meshcore.db` with a host-side
`sqlite3` or copy it with `cp` while CoreScope is running: the DB is in WAL
mode, and a plain file copy of a live WAL database can be inconsistent.

## What a backup does

1. **Pre-flight.** It checks the DB exists, the settings are valid and there is
   enough free disk. If any check fails, nothing is touched.
2. **Pauses ingestion.** It runs `supervisorctl stop corescope-ingestor`. The
   ingestor is the only process that writes (#1283). The read-only server keeps
   the site up throughout.
3. **Snapshots.** It runs `VACUUM INTO` to write a consistent, compacted copy,
   checks it with `PRAGMA quick_check`, compresses it with zstd (verified with
   `zstd -t`), and copies `config.json` and a `MANIFEST` next to it.
4. **Publishes** the backup as `backups/<UTC timestamp>_<version>-<commit>/`,
   then deletes all but the newest `CORESCOPE_BACKUP_KEEP` backups (default 5).
5. **Resumes ingestion.**

If anything fails, the script deletes the partial backup, restarts the
ingestor and exits **75**. Watchtower treats exit 75 from a `pre-update` hook
as "skip this update", so the old container keeps running. Exit 0 means the
backup was taken and the update can proceed.

```
backups/20261201T034951Z_v4.6.0-abc1234/
├── MANIFEST          # created_at, label, sizes, check result, config present/missing
├── config.json
└── meshcore.db.zst
```

### Settings (environment variables on the container)

| Variable | Default | Notes |
|---|---|---|
| `CORESCOPE_BACKUP_DIR` | `/app/data/backups` | Inside the data volume by default. |
| `CORESCOPE_BACKUP_KEEP` | `5` | Number of backups kept after rotation. |
| `CORESCOPE_BACKUP_MIN_FREE_MB` | 1.2 × DB size + 1 GiB | Required free space. Below it, the update is skipped. |
| `CORESCOPE_DB` | `/app/data/meshcore.db` | |
| `CORESCOPE_CONFIG` | `/app/data/config.json` | |

### Size and duration

zstd compresses a CoreScope DB about 10×. A 1.84 GB DB became a 183 MB
backup. While the snapshot is being made, it also needs about the DB's size in
temporary space, which is deleted afterwards.

Ingestion is paused for the whole run. On a 1.84 GB DB under Docker Desktop
(macOS) the steps took 33 s for the snapshot, 22 s for `quick_check` and 14 s
for compression: about 76 s in total. Time grows roughly with DB size, and
native Linux disks are usually faster than Docker Desktop's file sharing. The
log prints elapsed seconds for each step, so check a real run on your host.

## Taking a backup by hand

```sh
docker exec corescope-prod /app/scripts/pre-update-backup.sh
```

## Restoring

Restoring replaces the live DB, so CoreScope must be stopped. The script
refuses to run while supervisord is up. Restore from a one-off container that
uses the same data volume:

```sh
docker compose stop prod

# See what is available
docker compose run --rm --no-deps --entrypoint /app/scripts/restore-backup.sh prod list

# Restore the DB (add --with-config to also restore config.json)
docker compose run --rm --no-deps --entrypoint /app/scripts/restore-backup.sh prod \
    20261201T034951Z_v4.6.0-abc1234

docker compose start prod
```

The restore script verifies the backup before touching anything, and it
never deletes the current files. It moves them aside as
`meshcore.db.pre-restore-<timestamp>` (with its `-wal`/`-shm` files) and
`config.json.pre-restore-<timestamp>`. Once the restored instance looks right,
delete those files yourself.

**Rolling back an update:** to go back to the previous image, also restore
the backup taken just before the update. The newer ingestor may have migrated
the schema on startup, and the older image is not guaranteed to understand
the migrated DB. The backup's name shows which version it was taken from.

## Wiring it to Watchtower

The hook only runs automatically if Watchtower is configured to call it. That
needs lifecycle hooks enabled on Watchtower and labels on the CoreScope
container. Compose examples are covered in the deployment docs (follow-up).
