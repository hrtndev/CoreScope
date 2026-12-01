#!/bin/sh
# pre-update-backup.sh — consistent SQLite + config.json backup taken right
# before the container is replaced with a new image.
#
# Designed as a Watchtower `pre-update` lifecycle hook: Watchtower runs it
# INSIDE the old container (docker exec) after pulling the new image and
# before stopping the container. It can also be run by hand:
#   docker exec corescope-prod /app/scripts/pre-update-backup.sh
#
# What it does:
#   1. Pre-flight: DB exists, settings valid, enough free disk. On failure
#      nothing is touched.
#   2. Stops the ingestor (the only writer, see #1283) via supervisorctl so
#      the DB does not change. The read-only server keeps serving the site.
#   3. VACUUM INTO a fresh snapshot, PRAGMA quick_check it, zstd-compress it,
#      copy config.json next to it, write a MANIFEST.
#   4. Publishes the backup as <UTC timestamp>_<version label>/, then keeps
#      only the newest CORESCOPE_BACKUP_KEEP backups.
#   5. Restarts the ingestor. If Watchtower then fails to swap containers,
#      ingestion simply carries on instead of silently staying stopped.
#
# Exit codes: 0 = backup taken, proceed with the update.
#             75 = backup NOT taken; Watchtower skips the update (EX_TEMPFAIL)
#                  and the old container keeps running with its ingestor up.
#
# Settings (environment):
#   CORESCOPE_DB                DB file            (/app/data/meshcore.db)
#   CORESCOPE_CONFIG            config.json        (first of /app/data/config.json, /app/config.json)
#   CORESCOPE_BACKUP_DIR        backup directory   (/app/data/backups)
#   CORESCOPE_BACKUP_KEEP       backups to keep    (5)
#   CORESCOPE_BACKUP_MIN_FREE_MB  required free MB; default is 1.2 x DB size + 1 GiB
#   CORESCOPE_BACKUP_LABEL      name suffix; default "<version>-<commit>" from the server
#   CORESCOPE_HEALTH_URL        where to read version/commit (http://127.0.0.1:3000/api/health)
#   CORESCOPE_SUPERVISORCTL     supervisorctl command (supervisorctl -s $SUPERVISORCTL_DEFAULT_URL)
#
# Requires: POSIX sh, sqlite3, zstd, df, and wget or curl (label only).

set -u

SUPERVISORCTL_DEFAULT_URL="unix:///var/run/supervisor.sock"
INGESTOR_PROGRAM="corescope-ingestor"
EX_SKIP=75

DB="${CORESCOPE_DB:-/app/data/meshcore.db}"
# config.json lives in the data volume (/app/data/config.json, symlinked to
# /app/config.json by the entrypoint) or is bind-mounted read-only straight
# at /app/config.json. Back up whichever exists; cp follows the symlink.
CONFIG="${CORESCOPE_CONFIG:-}"
if [ -z "$CONFIG" ]; then
    for candidate in ${CORESCOPE_CONFIG_CANDIDATES:-/app/data/config.json /app/config.json}; do
        if [ -f "$candidate" ]; then CONFIG="$candidate"; break; fi
    done
fi
BACKUP_DIR="${CORESCOPE_BACKUP_DIR:-/app/data/backups}"
KEEP="${CORESCOPE_BACKUP_KEEP:-5}"
MIN_FREE_MB="${CORESCOPE_BACKUP_MIN_FREE_MB:-}"
HEALTH_URL="${CORESCOPE_HEALTH_URL:-http://127.0.0.1:3000/api/health}"
SUPERVISORCTL="${CORESCOPE_SUPERVISORCTL:-supervisorctl -s $SUPERVISORCTL_DEFAULT_URL}"

WORK=""
INGESTOR_STOPPED=0

START_S="$(date +%s)"
log() { echo "[pre-update-backup] +$(( $(date +%s) - START_S ))s $*"; }

# skip <reason> — abort without a backup: clean up, bring the ingestor back,
# and tell Watchtower to skip this update.
skip() {
    log "SKIPPING UPDATE: $*"
    if [ -n "$WORK" ] && [ -d "$WORK" ]; then
        rm -rf "$WORK"
    fi
    if [ "$INGESTOR_STOPPED" -eq 1 ]; then
        start_ingestor
    fi
    exit "$EX_SKIP"
}

start_ingestor() {
    if $SUPERVISORCTL start "$INGESTOR_PROGRAM" >/dev/null 2>&1; then
        log "ingestor restarted"
    else
        log "WARNING: could not restart $INGESTOR_PROGRAM — check 'supervisorctl status'"
    fi
    INGESTOR_STOPPED=0
}

is_positive_int() {
    case "$1" in
        ''|*[!0-9]*) return 1 ;;
    esac
    [ "$1" -gt 0 ]
}

file_bytes() { # size of $1 in bytes, 0 if absent
    # stat reads metadata only; BusyBox `wc -c` reads the whole file
    # (~6 s per 2 GB), which matters on a 50+ GB database.
    [ -f "$1" ] || { echo 0; return; }
    stat -c %s "$1" 2>/dev/null || stat -f %z "$1" 2>/dev/null || wc -c < "$1" | tr -d ' '
}

# version_label — "<version>-<commit7>" from the running server, sanitised
# to [A-Za-z0-9._-]; "unknown" when unavailable.
version_label() {
    raw="${CORESCOPE_BACKUP_LABEL:-}"
    if [ -z "$raw" ]; then
        body=""
        if command -v wget >/dev/null 2>&1; then
            body="$(wget -q -T 5 -O - "$HEALTH_URL" 2>/dev/null)"
        elif command -v curl >/dev/null 2>&1; then
            body="$(curl -fsS -m 5 "$HEALTH_URL" 2>/dev/null)"
        fi
        ver="$(printf '%s' "$body" | sed -n 's/.*"version":"\([^"]*\)".*/\1/p')"
        sha="$(printf '%s' "$body" | sed -n 's/.*"commit":"\([^"]*\)".*/\1/p' | cut -c1-7)"
        [ "$ver" = "unknown" ] && ver=""
        [ "$sha" = "unknown" ] && sha=""
        raw="${ver}${ver:+${sha:+-}}${sha}"
    fi
    clean="$(printf '%s' "$raw" | tr -c 'A-Za-z0-9._-' '_')"
    echo "${clean:-unknown}"
}

# ----- 1. pre-flight (nothing touched yet) -----------------------------------
if ! is_positive_int "$KEEP"; then
    skip "CORESCOPE_BACKUP_KEEP must be a positive integer (got '$KEEP')"
fi
if [ -n "$MIN_FREE_MB" ] && ! is_positive_int "$MIN_FREE_MB"; then
    skip "CORESCOPE_BACKUP_MIN_FREE_MB must be a positive integer (got '$MIN_FREE_MB')"
fi
case "$DB$BACKUP_DIR" in
    *"'"*) skip "paths must not contain a single quote: '$DB' / '$BACKUP_DIR'" ;;
esac
if [ ! -f "$DB" ]; then
    skip "database not found: $DB"
fi
for tool in sqlite3 zstd df; do
    command -v "$tool" >/dev/null 2>&1 || skip "required tool missing: $tool"
done
mkdir -p "$BACKUP_DIR" || skip "cannot create $BACKUP_DIR"

# Leftovers from an interrupted run are never valid backups.
for stale in "$BACKUP_DIR"/.in-progress-*; do
    [ -e "$stale" ] || continue
    log "removing incomplete backup from an earlier run: $(basename "$stale")"
    rm -rf "$stale"
done

DB_BYTES=$(( $(file_bytes "$DB") + $(file_bytes "$DB-wal") ))
if [ -n "$MIN_FREE_MB" ]; then
    NEED_KB=$(( MIN_FREE_MB * 1024 ))
else
    # Uncompressed snapshot (~DB size) + compressed copy + 1 GiB headroom.
    NEED_KB=$(( DB_BYTES / 1024 * 6 / 5 + 1048576 ))
fi
FREE_KB="$(df -Pk "$BACKUP_DIR" | awk 'NR == 2 { print $4 }')"
if ! is_positive_int "$FREE_KB" || [ "$FREE_KB" -lt "$NEED_KB" ]; then
    skip "not enough free space in $BACKUP_DIR: need $((NEED_KB / 1024)) MB, have $(( ${FREE_KB:-0} / 1024 )) MB"
fi

TS="$(date -u +%Y%m%dT%H%M%SZ)"
LABEL="$(version_label)"
log "starting backup $TS ($LABEL) of $DB ($((DB_BYTES / 1048576)) MB)"

# ----- 2. stop the only writer ------------------------------------------------
if $SUPERVISORCTL stop "$INGESTOR_PROGRAM" >/dev/null 2>&1; then
    INGESTOR_STOPPED=1
    log "ingestor stopped"
else
    # Already down (crashed/stopped) is fine — the DB is quiet either way.
    state="$($SUPERVISORCTL status "$INGESTOR_PROGRAM" 2>/dev/null)"
    case "$state" in
        *STOPPED*|*EXITED*|*FATAL*|*BACKOFF*)
            INGESTOR_STOPPED=1
            log "ingestor was not running ($state); continuing"
            ;;
        *)
            skip "could not stop $INGESTOR_PROGRAM via supervisorctl"
            ;;
    esac
fi

# ----- 3. snapshot, verify, compress -----------------------------------------
WORK="$BACKUP_DIR/.in-progress-$TS"
mkdir "$WORK" || skip "cannot create $WORK"

# VACUUM INTO writes a consistent, compacted copy and works on a read-only
# connection; the busy timeout covers a reader holding a lock briefly.
if ! sqlite3 -readonly -cmd ".timeout 60000" "$DB" "VACUUM INTO '$WORK/meshcore.db'" >/dev/null 2>&1; then
    skip "VACUUM INTO failed for $DB"
fi
log "snapshot written"
CHECK="$(sqlite3 -readonly "$WORK/meshcore.db" "PRAGMA quick_check" 2>&1)"
if [ "$CHECK" != "ok" ]; then
    skip "snapshot failed PRAGMA quick_check: $(printf '%s' "$CHECK" | head -3)"
fi
log "snapshot passed quick_check"
SNAP_BYTES="$(file_bytes "$WORK/meshcore.db")"
if ! zstd -q -T0 --rm "$WORK/meshcore.db" -o "$WORK/meshcore.db.zst"; then
    skip "zstd compression failed"
fi
zstd -q -t "$WORK/meshcore.db.zst" || skip "compressed snapshot failed zstd -t"

CONFIG_STATE="missing"
if [ -n "$CONFIG" ] && [ -f "$CONFIG" ]; then
    cp -p "$CONFIG" "$WORK/config.json" || skip "cannot copy $CONFIG"
    CONFIG_STATE="present"
fi

cat > "$WORK/MANIFEST" <<EOF || skip "cannot write MANIFEST"
created_at=$TS
label=$LABEL
source_db=$DB
source_config=${CONFIG:-none}
snapshot_bytes=$SNAP_BYTES
compressed_bytes=$(file_bytes "$WORK/meshcore.db.zst")
check=quick_check ok
config=$CONFIG_STATE
EOF

# ----- 4. publish + rotate ----------------------------------------------------
FINAL="$BACKUP_DIR/${TS}_${LABEL}"
n=1
while [ -e "$FINAL" ]; do
    FINAL="$BACKUP_DIR/${TS}_${LABEL}-$n"
    n=$((n + 1))
done
mv "$WORK" "$FINAL" || skip "cannot publish backup to $FINAL"
WORK=""
log "backup written: $FINAL ($(( $(file_bytes "$FINAL/meshcore.db.zst") / 1048576 )) MB compressed)"

COUNT="$(ls -1 "$BACKUP_DIR" | grep -cE '^[0-9]{8}T[0-9]{6}Z_')"
if [ "$COUNT" -gt "$KEEP" ]; then
    ls -1 "$BACKUP_DIR" | grep -E '^[0-9]{8}T[0-9]{6}Z_' | sort | head -n $((COUNT - KEEP)) |
    while IFS= read -r old; do
        [ -d "$BACKUP_DIR/$old" ] || continue
        log "rotating out old backup: $old"
        rm -rf "${BACKUP_DIR:?}/$old"
    done
fi

# ----- 5. resume ingestion ----------------------------------------------------
start_ingestor
log "done"
exit 0
