#!/usr/bin/env bash
# Real SQLite, real manage.sh CLI. Only the Docker transport and a checkpoint
# injection at the old raw-copy boundary are stubbed; no daemon is contacted.
set -euo pipefail

manage_sh=$(cd "$(dirname "$0")/../.." && pwd)/manage.sh
sqlite=$(command -v sqlite3) || { echo 'sqlite3 is required' >&2; exit 1; }
python=$(command -v python3) || { echo 'python3 is required' >&2; exit 1; }
scratch=$(mktemp -d)
writer_pid=
cleanup() {
  if [ -n "$writer_pid" ]; then
    kill "$writer_pid" 2>/dev/null || true
    wait "$writer_pid" 2>/dev/null || true
  fi
  rm -rf "$scratch"
}
trap cleanup EXIT
mkdir "$scratch/bin"

# Use the current store's actual table definitions and seed revision.
awk '/`CREATE TABLE IF NOT EXISTS/{table=1} table || /`INSERT OR IGNORE INTO hash_regions_save_revision/ { sub(/^[[:space:]]*`/, ""); if (sub(/`,$/, ";")) table=0; print }' \
  "${manage_sh%/*}/internal/admindb/admindb.go" > "$scratch/admin-schema.sql"

cat > "$scratch/bin/docker" <<'STUB'
#!/usr/bin/env bash
set -eu
case "$1" in
  compose)
    shift
    if [ "$1" = version ]; then exit 0; fi
    if [ "$1" = -f ]; then shift 2; fi
    printf '%s\n' "$*" >> "$FIXTURE/compose.log"
    case "$*" in
      'stop prod')
        [ "$STOP_STATUS" = 0 ] || exit "$STOP_STATUS"
        if [ "$STOP_LEAVES_RUNNING" = no ]; then touch "$FIXTURE/stopped"; fi
        exit 0
        ;;
      'up -d prod') rm -f "$FIXTURE/stopped"; exit 0 ;;
    esac
    ;;
  ps)
    if [ "$RUNNING" = yes ] && [ ! -e "$FIXTURE/stopped" ]; then printf 'corescope-prod\n'; fi
    exit 0
    ;;
  cp)
    case "$2" in
      corescope-prod:/app/data/*) exec "$REAL_CP" "$CONTAINER_DATA/${2##*/}" "$3" ;;
    esac
    ;;
  exec|run)
    transport=$1
    shift
    if [ "$transport" = exec ]; then
      [ "$1" = corescope-prod ] && [ "$RUNNING" = yes ] || exit 92
      shift
    else
      [ "$1" = --rm ] || exit 92
      shift
      while [[ "$1" = --* || "$1" = -i ]]; do
        case "$1" in --network|--entrypoint|--mount) shift ;; esac
        shift
      done
      [ "$1" = corescope:latest ] || exit 92
      shift
      set -- sh "$@"
    fi
    [ "$1" = sh ] && [ "$2" = -c ] || exit 92
    printf '%s\n' "$transport" >> "$FIXTURE/transport.log"
    args=()
    for arg in "$@"; do
      case "$arg" in
        /app/data/admin.db) args+=("$CONTAINER_DATA/admin.db") ;;
        *) args+=("$arg") ;;
      esac
    done
    if [ "$TRUNCATE_SNAPSHOT" = yes ]; then
      "${args[@]}" > "$FIXTURE/stream"
      dd if="$FIXTURE/stream" bs=512 count=1 2>/dev/null
      exit 0
    fi
    exec "${args[@]}"
    ;;
esac
printf 'Unexpected Docker invocation: %s\n' "$*" >&2
exit 91
STUB

cat > "$scratch/bin/cp" <<'STUB'
#!/usr/bin/env bash
set -eu
if [ "${FAIL_RESTORE_COPY:-no}" = yes ] && [ "$1" = "$FIXTURE/archive/config.json" ]; then
  echo 'injected restore copy failure' >&2
  exit 1
fi
"$REAL_CP" "$@"
if [ "${CHECKPOINT_ON_COPY:-no}" = yes ] && [ "$1" = "$CONTAINER_DATA/admin.db" ]; then
  # The copied main file is readable but is missing the committed WAL row.
  [ "$(sqlite3 -readonly "$2" 'PRAGMA quick_check; SELECT count(*) FROM hash_region_proposals;')" = $'ok\n0' ]
  [ "$(sqlite3 "$1" 'PRAGMA wal_checkpoint(TRUNCATE);')" = '0|0|0' ]
  printf 'checkpoint observed\n' > "$FIXTURE/checkpoint"
fi
STUB
cat > "$scratch/bin/sqlite3" <<'STUB'
#!/usr/bin/env bash
set -eu
"$REAL_SQLITE" "$@"
last=${!#}
case "$SQLITE_LATE_FAILURE:$last" in
  journal:'PRAGMA journal_mode=DELETE;'|check:*'PRAGMA foreign_key_check;'*)
    touch "$FIXTURE/sqlite-failure-injected"
    exit 73
    ;;
esac
STUB
chmod +x "$scratch/bin/docker" "$scratch/bin/cp" "$scratch/bin/sqlite3"
real_cp=$(command -v cp)

fixture() {
  if [ -n "$writer_pid" ]; then
    kill "$writer_pid" 2>/dev/null || true
    wait "$writer_pid" 2>/dev/null || true
    writer_pid=
  fi
  root="$scratch/$1"
  prod="$root/prod"
  container_data="$prod"
  running=yes
  stop_status=0
  stop_leaves_running=no
  checkpoint=no
  truncate_snapshot=no
  sqlite_late_failure=no
  fail_restore_copy=no
  mkdir -p "$prod" "$root/work"
  printf 'synthetic current packet data\n' > "$prod/meshcore.db"
  printf '{}\n' > "$prod/config.json"
}

manage() (
  cd "$root/work"
  exec env -i PATH="$scratch/bin:$PATH" HOME="$root" TMPDIR="$scratch" \
    FIXTURE="$root" PROD_DATA_DIR="$prod" CONTAINER_DATA="$container_data" \
    RUNNING="$running" STOP_STATUS="$stop_status" STOP_LEAVES_RUNNING="$stop_leaves_running" \
    CHECKPOINT_ON_COPY="$checkpoint" TRUNCATE_SNAPSHOT="$truncate_snapshot" \
    SQLITE_LATE_FAILURE="$sqlite_late_failure" FAIL_RESTORE_COPY="$fail_restore_copy" \
    REAL_SQLITE="$sqlite" REAL_CP="$real_cp" MQTT_BROKER=mqtts://broker.example:8883 \
    bash "$manage_sh" "$@"
)

wal_writer() {
  "$sqlite" "$container_data/admin.db" < "$scratch/admin-schema.sql"
  "$python" - "$container_data/admin.db" "$root/committed" <<'PY' &
import pathlib, sqlite3, sys, time
with sqlite3.connect(sys.argv[1]) as db:
    assert db.execute('PRAGMA journal_mode=WAL').fetchone() == ('wal',)
    db.execute('PRAGMA wal_autocheckpoint=0')
    db.execute("INSERT INTO hash_region_proposals (name,note,geometry_json,created_at,updated_at) VALUES ('fixture','committed in WAL','[]','fixture','fixture')")
    db.execute("INSERT INTO hash_region_proposal_events (proposal_id,revision,kind,actor_type,note,created_at) VALUES (1,1,'submitted','visitor','committed in WAL','fixture')")
    db.commit()
    pathlib.Path(sys.argv[2]).touch()
    time.sleep(60)
PY
  writer_pid=$!
  local i
  for ((i=0; i<100; i++)); do
    if [ -f "$root/committed" ]; then return 0; fi
    sleep .05
  done
  return 1
}

failures=0
run() {
  if "$@"; then
    printf 'PASS: %s\n' "$1"
  else
    printf 'FAIL: %s\n' "$1" >&2
    failures=$((failures + 1))
  fi
}

snapshot_has_wal_history() {
  local snapshot="$root/archive/admin.db" result source_count
  [ -f "$snapshot" ] || { echo 'snapshot missing' >&2; return 1; }
  result=$("$sqlite" -batch -bail -readonly "$snapshot" 'PRAGMA quick_check; SELECT count(*) FROM hash_region_proposals; SELECT note FROM hash_region_proposal_events;') || return 1
  source_count=$("$sqlite" -batch -bail -readonly "$container_data/admin.db" 'SELECT count(*) FROM hash_region_proposals;') || return 1
  if [ "$result" != $'ok\n1\ncommitted in WAL' ]; then
    printf 'source rows=%s; snapshot quick_check/rows/event note: %q\n' "$source_count" "$result" >&2
    return 1
  fi
  [ "$source_count" = 1 ] && [ ! -e "$root/archive/admin.db-wal" ] && [ ! -e "$root/archive/admin.db-shm" ]
}

backup_survives_checkpoint_between_raw_copies() {
  fixture checkpoint
  checkpoint=yes
  wal_writer || return 1
  manage backup "$root/archive" || return 1
  if [ -f "$root/checkpoint" ]; then echo 'deterministic checkpoint injected after copying the main file'; fi
  snapshot_has_wal_history
}

backup_includes_container_only_wal() {
  fixture container-only
  container_data="$root/container-data"
  mkdir "$container_data"
  wal_writer || return 1
  manage backup "$root/archive" || return 1
  snapshot_has_wal_history
}

backup_verifies_admin_schema() {
  fixture wrong-schema
  "$sqlite" "$prod/admin.db" 'CREATE TABLE unrelated (id INTEGER);' || return 1
  if manage backup "$root/archive" > "$root/result" 2>&1; then
    echo 'backup succeeded for an unrelated SQLite database' >&2
    return 1
  fi
  [ ! -e "$root/archive/admin.db" ] && ! grep -q 'Backup complete' "$root/result"
}

backup_offline_reads_retained_wal() {
  fixture offline
  running=no
  wal_writer || return 1
  # SIGKILL simulates an unclean exit: the committed WAL still exists.
  kill -KILL "$writer_pid" && { wait "$writer_pid" 2>/dev/null || :; } || return 1
  writer_pid=
  [ -s "$prod/admin.db-wal" ] || return 1
  manage backup "$root/archive" || return 1
  snapshot_has_wal_history
}

backup_warns_when_admin_is_absent() {
  fixture absent
  running=no
  manage backup "$root/archive" > "$root/result" 2>&1 || return 1
  grep -q 'admin.db not found' "$root/result" && [ ! -e "$root/archive/admin.db" ]
}

backup_rejects_truncated_transfer_before_publishing() {
  fixture truncated-transfer
  truncate_snapshot=yes
  wal_writer || return 1
  if manage backup "$root/archive" > "$root/result" 2>&1; then
    echo 'backup published a truncated SQLite stream from a successful Docker command' >&2
    return 1
  fi
  [ ! -e "$root/archive/admin.db" ] && [ ! -e "$root/archive/admin.db.sha256" ] &&
    ! grep -q 'Backup complete' "$root/result"
}

packet_archive() {
  mkdir -p "$root/archive" || return 1
  printf 'synthetic archive packet data\n' > "$root/archive/meshcore.db"
}

recoverable_archive() {
  wal_writer || return 1
  manage backup "$root/archive" > "$root/backup.log" 2>&1 || return 1
  kill "$writer_pid" && { wait "$writer_pid" 2>/dev/null || :; } || return 1
  writer_pid=
  # Simulate total admin state loss only in this disposable fixture.
  rm -- "$prod/admin.db" "$prod/admin.db-wal" "$prod/admin.db-shm" || return 1
  packet_archive
}

restore() { printf 'y\n' | manage restore "$root/archive" "$@" > "$root/result" 2>&1; }

packet_state_is_unchanged() {
  [ "$(< "$prod/meshcore.db")" = 'synthetic current packet data' ]
}

restore_recovers_verified_history_into_clean_directory() {
  fixture recover
  recoverable_archive || return 1
  restore --recover-admin || { cat "$root/result" >&2; return 1; }
  cmp -s "$root/archive/admin.db" "$prod/admin.db" || return 1
  [ "$("$sqlite" -readonly "$prod/admin.db" 'SELECT note FROM hash_region_proposal_events;')" = 'committed in WAL' ] &&
    [ "$(< "$prod/meshcore.db")" = 'synthetic archive packet data' ] &&
    [ "$(< "$root/compose.log")" = $'stop prod\nup -d prod' ]
}

restore_does_not_undo_newer_redaction() {
  fixture redacted
  recoverable_archive || return 1
  cp "$root/archive/admin.db" "$prod/admin.db" || return 1
  "$sqlite" "$prod/admin.db" <<'SQL' || return 1
UPDATE hash_region_proposals SET note='', note_redacted=1;
UPDATE hash_region_proposal_events SET note='', redacted=1;
INSERT INTO hash_region_proposal_events (proposal_id,revision,kind,actor_type,redaction_target,created_at)
VALUES (1,1,'redaction','admin',1,'fixture');
SQL
  if restore --recover-admin; then
    echo 'explicit recovery overwrote an existing admin database' >&2
    return 1
  fi
  [ ! -e "$root/compose.log" ] && packet_state_is_unchanged || return 1
  restore || { cat "$root/result" >&2; return 1; }
  grep -q 'leaving current admin state unchanged' "$root/result" &&
    [ "$("$sqlite" -readonly "$prod/admin.db" 'SELECT note_redacted FROM hash_region_proposals; SELECT kind,redacted,note FROM hash_region_proposal_events ORDER BY id;')" = $'1\nsubmitted|1|\nredaction|0|' ] &&
    [ "$(< "$prod/meshcore.db")" = 'synthetic archive packet data' ]
}

restore_rejects_unverified_legacy_admin_copy() {
  fixture legacy-admin
  recoverable_archive || return 1
  rm "$root/archive/admin.db.sha256" || return 1
  if restore --recover-admin; then
    echo 'recovery accepted admin state with no snapshot checksum' >&2
    return 1
  fi
  [ ! -e "$root/compose.log" ] && [ ! -e "$prod/admin.db" ] && packet_state_is_unchanged
}

restore_validates_sqlite_before_stop_or_overwrite() {
  fixture corrupt
  packet_archive || return 1
  printf 'not a database\n' > "$root/archive/admin.db"
  # A matching digest is not sufficient: SQLite must verify it independently.
  "$python" - "$root/archive/admin.db" <<'PY' > "$root/archive/admin.db.sha256" || return 1
import hashlib, pathlib, sys
print(hashlib.sha256(pathlib.Path(sys.argv[1]).read_bytes()).hexdigest())
PY
  if restore --recover-admin; then
    echo 'recovery accepted a non-SQLite admin database with a matching checksum' >&2
    return 1
  fi
  [ "$(< "$root/transport.log")" = run ] && [ ! -e "$root/compose.log" ] &&
    [ ! -e "$prod/admin.db" ] && [ ! -e "$root/work/backups" ] && packet_state_is_unchanged
}

restore_aborts_if_stop_fails() {
  fixture stop-error
  recoverable_archive || return 1
  stop_status=7
  if restore --recover-admin; then
    echo 'restore succeeded despite failed production stop' >&2
    return 1
  fi
  [ "$(< "$root/compose.log")" = 'stop prod' ] && [ ! -e "$prod/admin.db" ] && packet_state_is_unchanged
}

restore_aborts_if_prod_is_still_running() {
  fixture still-running
  recoverable_archive || return 1
  stop_leaves_running=yes
  if restore --recover-admin; then
    echo 'restore succeeded with production still running' >&2
    return 1
  fi
  [ "$(< "$root/compose.log")" = 'stop prod' ] && [ ! -e "$prod/admin.db" ] && packet_state_is_unchanged
}

restore_rejects_existing_admin_sidecars() {
  fixture orphaned-target
  recoverable_archive || return 1
  printf 'synthetic retained sidecar\n' > "$prod/admin.db-wal"
  if restore --recover-admin; then
    echo 'restore overwrote an existing admin sidecar' >&2
    return 1
  fi
  [ ! -e "$root/compose.log" ] && [ ! -e "$prod/admin.db" ] &&
    [ "$(< "$prod/admin.db-wal")" = 'synthetic retained sidecar' ] && packet_state_is_unchanged
}

restore_supports_archive_without_admin_state() {
  fixture legacy-no-admin
  recoverable_archive || return 1
  mv "$root/archive/admin.db" "$prod/admin.db" || return 1
  rm "$root/archive/admin.db.sha256" || return 1
  cp "$prod/admin.db" "$root/before.db" || return 1
  if restore --recover-admin; then return 1; fi
  [ ! -e "$root/compose.log" ] && packet_state_is_unchanged || return 1
  restore || { cat "$root/result" >&2; return 1; }
  cmp -s "$root/before.db" "$prod/admin.db" && grep -q 'Backup has no admin.db' "$root/result" &&
    [ "$(< "$prod/meshcore.db")" = 'synthetic archive packet data' ]
}

backup_rejects_late_sqlite_failure() {
  local mode=$1
    fixture "late-backup-$mode"
    "$sqlite" "$prod/admin.db" < "$scratch/admin-schema.sql" || return 1
    sqlite_late_failure=$mode
    if manage backup "$root/archive" > "$root/result" 2>&1; then
      echo "backup accepted late SQLite $mode failure" >&2
      return 1
    fi
    [ -e "$root/sqlite-failure-injected" ] && [ ! -e "$root/archive/admin.db" ] &&
      [ ! -e "$root/archive/admin.db.sha256" ] || return 1
}

restore_rejects_late_sqlite_failure() {
  fixture late-recovery
  recoverable_archive || return 1
  sqlite_late_failure=check
  if restore --recover-admin; then
    echo 'recovery accepted late SQLite failure' >&2
    return 1
  fi
  [ -e "$root/sqlite-failure-injected" ] && [ ! -e "$root/compose.log" ] &&
    [ ! -e "$prod/admin.db" ] && packet_state_is_unchanged
}

restore_does_not_install_admin_after_copy_failure() {
  fixture restore-copy-failure
  recoverable_archive || return 1
  printf '{}\n' > "$root/archive/config.json"
  fail_restore_copy=yes
  if restore --recover-admin; then
    echo 'recovery succeeded despite a failed config copy' >&2
    return 1
  fi
  grep -q 'injected restore copy failure' "$root/result" &&
    [ "$(< "$root/compose.log")" = 'stop prod' ] && [ ! -e "$prod/admin.db" ]
}

restore_preserves_corrupt_admin_without_weakening_backup() {
  fixture corrupt-current-admin
  packet_archive || return 1
  printf 'not a current admin database\n' > "$prod/admin.db"
  cp "$prod/admin.db" "$root/before.db" || return 1
  if manage backup "$root/explicit-backup" > "$root/backup.log" 2>&1; then
    echo 'explicit backup accepted corrupt admin state' >&2
    return 1
  fi
  [ ! -e "$root/explicit-backup/admin.db" ] || return 1
  restore || { cat "$root/result" >&2; return 1; }
  local safety=( "$root"/work/backups/corescope-pre-restore-* )
  [ "${#safety[@]}" = 1 ] && [ -f "${safety[0]}/meshcore.db" ] &&
    [ ! -e "${safety[0]}/admin.db" ] || return 1
  cmp -s "$root/before.db" "$prod/admin.db" &&
    [ "$(< "$prod/meshcore.db")" = 'synthetic archive packet data' ]
}

run backup_survives_checkpoint_between_raw_copies
run backup_includes_container_only_wal
run backup_verifies_admin_schema
run backup_offline_reads_retained_wal
run backup_warns_when_admin_is_absent
run backup_rejects_truncated_transfer_before_publishing
run restore_recovers_verified_history_into_clean_directory
run restore_does_not_undo_newer_redaction
run restore_rejects_unverified_legacy_admin_copy
run restore_validates_sqlite_before_stop_or_overwrite
run restore_aborts_if_stop_fails
run restore_aborts_if_prod_is_still_running
run restore_rejects_existing_admin_sidecars
run restore_supports_archive_without_admin_state
run backup_rejects_late_sqlite_failure journal
run backup_rejects_late_sqlite_failure check
run restore_rejects_late_sqlite_failure
run restore_does_not_install_admin_after_copy_failure
run restore_preserves_corrupt_admin_without_weakening_backup
[ "$failures" = 0 ] || exit 1
