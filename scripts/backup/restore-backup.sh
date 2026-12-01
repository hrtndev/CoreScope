#!/bin/sh
# restore-backup.sh — list or restore backups made by pre-update-backup.sh.
#
# Restoring replaces the live DB, so CoreScope must NOT be running. Run it in
# a one-off container while the main one is stopped (see docs/backups.md):
#   docker compose stop corescope
#   docker compose run --rm --no-deps --entrypoint /app/scripts/restore-backup.sh corescope list
#   docker compose run --rm --no-deps --entrypoint /app/scripts/restore-backup.sh corescope <backup> [--with-config]
#   docker compose start corescope
#
# The current DB (and its -wal/-shm) and, with --with-config, config.json are
# moved aside as *.pre-restore-<timestamp>, never deleted. --with-config only
# restores into the data volume (CORESCOPE_CONFIG, /app/data/config.json); if
# config.json is bind-mounted from the host instead, restore it on the host.
#
# Exit codes: 0 = done, 1 = restore failed (live files untouched),
#             2 = usage error / refused.
#
# Settings: CORESCOPE_DB, CORESCOPE_CONFIG, CORESCOPE_BACKUP_DIR,
# CORESCOPE_SUPERVISORCTL — same defaults as pre-update-backup.sh.
#
# Requires: POSIX sh, sqlite3, zstd.

set -u

DB="${CORESCOPE_DB:-/app/data/meshcore.db}"
CONFIG="${CORESCOPE_CONFIG:-/app/data/config.json}"
BACKUP_DIR="${CORESCOPE_BACKUP_DIR:-/app/data/backups}"
SUPERVISORCTL="${CORESCOPE_SUPERVISORCTL:-supervisorctl -s unix:///var/run/supervisor.sock}"

log() { echo "[restore-backup] $*"; }
die() { log "ERROR: $2"; exit "$1"; }

usage() {
    echo "usage: $0 list" >&2
    echo "       $0 <backup-name> [--with-config]" >&2
    exit 2
}

list_backups() {
    ls -1 "$BACKUP_DIR" 2>/dev/null | grep -E '^[0-9]{8}T[0-9]{6}Z_' | sort
}

[ $# -ge 1 ] || usage

if [ "$1" = "list" ]; then
    found=0
    for name in $(list_backups); do
        found=1
        size="$(du -h "$BACKUP_DIR/$name/meshcore.db.zst" 2>/dev/null | cut -f1)"
        cfg="no config"
        [ -f "$BACKUP_DIR/$name/config.json" ] && cfg="config.json"
        echo "$name  ${size:-?}  $cfg"
    done
    [ "$found" -eq 1 ] || log "no backups in $BACKUP_DIR"
    exit 0
fi

NAME="$1"
WITH_CONFIG=0
if [ $# -ge 2 ]; then
    [ "$2" = "--with-config" ] || usage
    WITH_CONFIG=1
fi

case "$NAME" in
    */*|.*) die 2 "invalid backup name: $NAME" ;;
esac
SRC="$BACKUP_DIR/$NAME"
if ! list_backups | grep -qxF "$NAME" || [ ! -f "$SRC/meshcore.db.zst" ]; then
    die 2 "no such backup: $NAME (run '$0 list')"
fi

# A reachable supervisord means CoreScope is running in this container.
if $SUPERVISORCTL pid >/dev/null 2>&1; then
    die 2 "CoreScope is running; stop it and restore from a one-off container (see header)"
fi

for tool in sqlite3 zstd; do
    command -v "$tool" >/dev/null 2>&1 || die 1 "required tool missing: $tool"
done

# --with-config only writes inside the data volume. If config.json is not
# there (e.g. bind-mounted read-only from the host), refuse before touching
# anything: the operator restores it on the host instead.
if [ "$WITH_CONFIG" -eq 1 ] && [ -f "$SRC/config.json" ] && [ ! -f "$CONFIG" ]; then
    die 2 "$CONFIG does not exist here, so config.json is probably mounted from the host. Restore it on the host instead: copy <data volume>/backups/$NAME/config.json over your mounted config file, then rerun without --with-config"
fi

TS="$(date -u +%Y%m%dT%H%M%SZ)"
TMP="$DB.restore-tmp-$TS"
cleanup_fail() { rm -f "$TMP"; die 1 "$1 — live files untouched"; }

log "verifying $NAME"
zstd -q -t "$SRC/meshcore.db.zst" || cleanup_fail "compressed backup is damaged"
zstd -q -d "$SRC/meshcore.db.zst" -o "$TMP" || cleanup_fail "decompression failed"
CHECK="$(sqlite3 -readonly "$TMP" "PRAGMA quick_check" 2>&1)"
[ "$CHECK" = "ok" ] || cleanup_fail "restored file failed PRAGMA quick_check: $CHECK"

# Move the live DB aside together with its WAL/SHM so the aside copy stays a
# complete, openable database (SQLite looks for "<name>-wal").
ASIDE="$DB.pre-restore-$TS"
if [ -f "$DB" ]; then
    mv "$DB" "$ASIDE" || cleanup_fail "cannot move current DB aside"
    for sfx in -wal -shm; do
        [ -f "$DB$sfx" ] && mv "$DB$sfx" "$ASIDE$sfx"
    done
    log "previous DB kept as $ASIDE"
fi
mv "$TMP" "$DB" || die 1 "could not move restored DB into place; previous DB is at $ASIDE"
log "restored DB from $NAME"

if [ "$WITH_CONFIG" -eq 1 ]; then
    if [ -f "$SRC/config.json" ]; then
        if [ -f "$CONFIG" ]; then
            mv "$CONFIG" "$CONFIG.pre-restore-$TS"
            log "previous config kept as $CONFIG.pre-restore-$TS"
        fi
        cp -p "$SRC/config.json" "$CONFIG" || die 1 "could not restore config.json"
        log "restored config.json from $NAME"
    else
        log "WARNING: $NAME has no config.json; config left unchanged"
    fi
fi

log "done — start CoreScope, check it, then delete the *.pre-restore-$TS files"
exit 0
