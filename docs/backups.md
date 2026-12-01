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
| `CORESCOPE_CONFIG` | first of `/app/data/config.json`, `/app/config.json` | `cp` follows symlinks; a read-only mount is fine for backups. |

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

Watchtower runs the hook through two settings on the Watchtower instance and
two labels on the CoreScope container.

### Watchtower instance

```yaml
services:
  watchtower:
    image: containrrr/watchtower:latest
    command:
      - "--interval"
      - "300"
      - "--enable-lifecycle-hooks"   # off by default; only containers with hook labels run hooks
      - "--stop-timeout"
      - "120s"                       # default 10s, then SIGKILL; CoreScope needs time to stop cleanly
      - "corescope"                  # container name(s) to watch, alongside any others
    volumes:
      - /var/run/docker.sock:/var/run/docker.sock
      - ${HOME}/.docker/config.json:/config.json   # GHCR credentials (private image)
```

- **Shared instance:** both flags are global, but they're safe alongside
  other apps. Hooks only run on containers that carry hook labels, and the
  stop timeout is only an upper bound.
- **Private image:** run `docker login ghcr.io` once on the host, as the user
  that starts Watchtower, with a token that has `read:packages`. If
  `~/.docker/config.json` contains `"credsStore"`, the credentials sit in a
  keyring that Watchtower cannot read. Mount a dedicated `config.json` with an
  inline `auths` entry instead.

### CoreScope container

```yaml
services:
  corescope:
    image: ghcr.io/nashmesh/corescope:latest   # moves only when a vX.Y.Z tag is released
    container_name: corescope
    labels:
      - "com.centurylinklabs.watchtower.lifecycle.pre-update=[ -x /app/scripts/pre-update-backup.sh ] && /app/scripts/pre-update-backup.sh || exit 75"
      - "com.centurylinklabs.watchtower.lifecycle.pre-update-timeout=0"
```

- **Why the hook command is wrapped.** Watchtower only skips an update when
  the hook exits **75**. Any other failure, such as a missing script (exit
  127) or a crash, lets the update proceed *without a backup*. The wrapper
  turns every outcome except a successful backup into 75, so a backup failure
  can never be followed by an update.
- **`pre-update-timeout=0`** disables Watchtower's 60-second hook limit. A
  backup of a large DB takes much longer than that.
- **The first switch must be manual.** An image released before this hook
  existed has no script, so the wrapper skips every update from it. To get
  onto a release that has the hook, take a backup by hand with the container
  stopped, then run `docker compose pull && docker compose up -d`. Every
  release after that goes through the hook automatically.

### Restoring with a host-mounted config.json

If `config.json` is bind-mounted from the host (for example
`./data/config.json:/app/config.json:ro`), the backup still includes it.
`restore-backup.sh --with-config` refuses in that layout because it can only
write inside the data volume. Restore the DB without `--with-config`, then
copy the config on the host:

```sh
cp ./data/meshcore-data/backups/<backup>/config.json ./data/config.json
```
