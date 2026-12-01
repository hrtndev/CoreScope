#!/usr/bin/env bash
# test-backup.sh — tests for scripts/backup/pre-update-backup.sh and
# scripts/backup/restore-backup.sh.
#
# The scripts under test are POSIX sh (they run on the Alpine/BusyBox
# runtime image), so they are executed with `sh`, never sourced into bash.
# supervisorctl is replaced by a stub that records every call; sqlite3 and
# zstd are real.
#
# Run: bash scripts/backup/test-backup.sh
# Requires: sqlite3, zstd. Exits non-zero if any case fails.

set -u

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT="$(cd "$SCRIPT_DIR/../.." && pwd)"
BACKUP_SH="$SCRIPT_DIR/pre-update-backup.sh"
RESTORE_SH="$SCRIPT_DIR/restore-backup.sh"

for tool in sqlite3 zstd; do
    if ! command -v "$tool" >/dev/null 2>&1; then
        echo "FAIL: required tool '$tool' not found" >&2
        exit 1
    fi
done

PASS=0
FAIL=0
pass() { PASS=$((PASS + 1)); }
fail() { FAIL=$((FAIL + 1)); echo "FAIL: $1" >&2; }
assert_eq() {
    if [ "$2" = "$3" ]; then pass; else fail "$1 — expected '$2' got '$3'"; fi
}
assert_true() { # label, then a command
    local label="$1"; shift
    if "$@"; then pass; else fail "$label"; fi
}

TMP_ROOT="$(mktemp -d)"
trap 'rm -rf "$TMP_ROOT"' EXIT

# new_env <name> — fresh data dir with a small WAL-mode DB, config.json and
# a supervisorctl stub. Sets: D (data dir), CALLS (stub call log), STUB.
new_env() {
    D="$TMP_ROOT/$1"
    mkdir -p "$D/data" "$D/bin"
    sqlite3 "$D/data/meshcore.db" >/dev/null <<'SQL'
PRAGMA journal_mode=WAL;
CREATE TABLE transmissions (id INTEGER PRIMARY KEY, hash TEXT);
INSERT INTO transmissions (hash) VALUES ('aa'), ('bb'), ('cc');
SQL
    printf '{"port": 3000}\n' > "$D/data/config.json"
    CALLS="$D/calls.log"
    : > "$CALLS"
    STUB="$D/bin/supervisorctl"
    cat > "$STUB" <<EOF
#!/bin/sh
echo "\$*" >> "$CALLS"
case "\$1" in
  stop)   exit \${FAKE_STOP_RC:-0} ;;
  start)  exit \${FAKE_START_RC:-0} ;;
  status) echo "\${FAKE_STATUS_OUT:-}"; exit \${FAKE_STATUS_RC:-3} ;;
  pid)    exit \${FAKE_PID_RC:-1} ;;
esac
exit 0
EOF
    chmod +x "$STUB"
}

# run_backup — run the hook against the current env; sets RC and OUT.
run_backup() {
    OUT="$(env \
        CORESCOPE_DB="$D/data/meshcore.db" \
        CORESCOPE_CONFIG="$D/data/config.json" \
        CORESCOPE_BACKUP_DIR="$D/data/backups" \
        CORESCOPE_SUPERVISORCTL="$STUB" \
        CORESCOPE_HEALTH_URL="http://127.0.0.1:9/unreachable" \
        "$@" \
        sh "$BACKUP_SH" 2>&1)"
    RC=$?
}

run_restore() {
    OUT="$(env \
        CORESCOPE_DB="$D/data/meshcore.db" \
        CORESCOPE_CONFIG="$D/data/config.json" \
        CORESCOPE_BACKUP_DIR="$D/data/backups" \
        CORESCOPE_SUPERVISORCTL="$STUB" \
        sh "$RESTORE_SH" "$@" 2>&1)"
    RC=$?
}

backups_in() { # list completed backup dirs (names only), sorted
    ls -1 "$1" 2>/dev/null | grep -E '^[0-9]{8}T[0-9]{6}Z_' | sort
}

# ----- happy path -------------------------------------------------------------
new_env happy
run_backup CORESCOPE_BACKUP_LABEL="v4.6.0-abc1234"
assert_eq "happy: exit code" "0" "$RC"
B="$(backups_in "$D/data/backups")"
assert_eq "happy: exactly one backup" "1" "$(printf '%s\n' "$B" | grep -c .)"
case "$B" in *_v4.6.0-abc1234) pass ;; *) fail "happy: label in name — got '$B'" ;; esac
BD="$D/data/backups/$B"
assert_true "happy: compressed DB present" test -s "$BD/meshcore.db.zst"
assert_true "happy: no uncompressed DB left" test ! -e "$BD/meshcore.db"
assert_true "happy: config.json copied" cmp -s "$D/data/config.json" "$BD/config.json"
assert_true "happy: MANIFEST present" test -s "$BD/MANIFEST"
assert_true "happy: MANIFEST names label" grep -q '^label=v4.6.0-abc1234$' "$BD/MANIFEST"
zstd -q -d -c "$BD/meshcore.db.zst" > "$D/check.db"
assert_eq "happy: backup rows intact" "3" "$(sqlite3 "$D/check.db" 'SELECT COUNT(*) FROM transmissions')"
assert_eq "happy: supervisorctl calls (stop, then start)" \
    "stop corescope-ingestor|start corescope-ingestor" "$(paste -sd'|' "$CALLS")"
assert_eq "happy: no in-progress dirs left" "" "$(ls -A "$D/data/backups" | grep '^\.in-progress' || true)"

# ----- rotation: keep newest 5 ------------------------------------------------
new_env rotate
mkdir -p "$D/data/backups"
for ts in 20260101T000000Z 20260102T000000Z 20260103T000000Z 20260104T000000Z \
          20260105T000000Z 20260106T000000Z; do
    mkdir "$D/data/backups/${ts}_old"
    : > "$D/data/backups/${ts}_old/meshcore.db.zst"
done
mkdir "$D/data/backups/manual-keep-me"
run_backup
assert_eq "rotate: exit code" "0" "$RC"
assert_eq "rotate: 5 backups remain" "5" "$(backups_in "$D/data/backups" | grep -c .)"
assert_true "rotate: oldest removed" test ! -e "$D/data/backups/20260101T000000Z_old"
assert_true "rotate: second-oldest removed" test ! -e "$D/data/backups/20260102T000000Z_old"
assert_true "rotate: newest old kept" test -d "$D/data/backups/20260106T000000Z_old"
assert_true "rotate: non-backup dir untouched" test -d "$D/data/backups/manual-keep-me"

new_env keep2
run_backup CORESCOPE_BACKUP_KEEP=2
run_backup CORESCOPE_BACKUP_KEEP=2
sleep 1
run_backup CORESCOPE_BACKUP_KEEP=2
assert_eq "keep=2: two backups remain" "2" "$(backups_in "$D/data/backups" | grep -c .)"

# ----- refusals: no ingestor stop, exit 75 ------------------------------------
new_env nospace
run_backup CORESCOPE_BACKUP_MIN_FREE_MB=999999999
assert_eq "no space: exit 75" "75" "$RC"
assert_eq "no space: supervisorctl untouched" "" "$(cat "$CALLS")"
assert_eq "no space: no backup" "" "$(backups_in "$D/data/backups")"

new_env nodb
rm -f "$D/data/meshcore.db"
run_backup
assert_eq "missing DB: exit 75" "75" "$RC"
assert_eq "missing DB: supervisorctl untouched" "" "$(cat "$CALLS")"

for bad in abc 0 -3; do
    new_env "badkeep$bad"
    run_backup CORESCOPE_BACKUP_KEEP="$bad"
    assert_eq "keep=$bad: exit 75" "75" "$RC"
    assert_eq "keep=$bad: supervisorctl untouched" "" "$(cat "$CALLS")"
done

new_env quote
run_backup CORESCOPE_BACKUP_DIR="$D/data/it's-backups"
assert_eq "quote in path: exit 75" "75" "$RC"

# ----- failures after stopping the ingestor: restart it, exit 75 --------------
new_env corrupt
printf 'this is not a sqlite database at all, just junk bytes......' > "$D/data/meshcore.db"
run_backup
assert_eq "corrupt DB: exit 75" "75" "$RC"
assert_eq "corrupt DB: ingestor restarted" \
    "stop corescope-ingestor|start corescope-ingestor" "$(paste -sd'|' "$CALLS")"
assert_eq "corrupt DB: no backup" "" "$(backups_in "$D/data/backups")"
assert_eq "corrupt DB: no in-progress dir left" "" "$(ls -A "$D/data/backups" 2>/dev/null | grep '^\.in-progress' || true)"

new_env stopfail
run_backup FAKE_STOP_RC=1
assert_eq "stop fails: exit 75" "75" "$RC"
assert_eq "stop fails: no backup" "" "$(backups_in "$D/data/backups")"

new_env alreadystopped
run_backup FAKE_STOP_RC=1 FAKE_STATUS_OUT="corescope-ingestor   FATAL   Exited too quickly"
assert_eq "ingestor already down: backup still taken" "0" "$RC"
assert_eq "ingestor already down: one backup" "1" "$(backups_in "$D/data/backups" | grep -c .)"
assert_true "ingestor already down: start attempted afterwards" grep -q '^start corescope-ingestor$' "$CALLS"

# ----- soft cases --------------------------------------------------------------
new_env noconfig
rm -f "$D/data/config.json"
run_backup
assert_eq "no config.json: still succeeds" "0" "$RC"
BD="$D/data/backups/$(backups_in "$D/data/backups")"
assert_true "no config.json: MANIFEST records it" grep -q '^config=missing$' "$BD/MANIFEST"

# Production mounts config.json read-only at /app/config.json, outside the
# data volume. With CORESCOPE_CONFIG unset the hook must find it there.
new_env mountedcfg
mkdir -p "$D/mounted"
mv "$D/data/config.json" "$D/mounted/config.json"
OUT="$(env CORESCOPE_DB="$D/data/meshcore.db" CORESCOPE_BACKUP_DIR="$D/data/backups" \
    CORESCOPE_SUPERVISORCTL="$STUB" CORESCOPE_HEALTH_URL="http://127.0.0.1:9/x" \
    CORESCOPE_CONFIG_CANDIDATES="$D/data/config.json $D/mounted/config.json" \
    sh "$BACKUP_SH" 2>&1)"; RC=$?
assert_eq "mounted config: exit 0" "0" "$RC"
BD="$D/data/backups/$(backups_in "$D/data/backups")"
assert_true "mounted config: copied from fallback path" cmp -s "$D/mounted/config.json" "$BD/config.json"
assert_true "mounted config: MANIFEST present" grep -q '^config=present$' "$BD/MANIFEST"

# Symlinked config (entrypoint links /app/config.json -> /app/data/config.json):
# the backup must hold the file contents, not a dangling link.
new_env symlinkcfg
mkdir -p "$D/app"
ln -s "$D/data/config.json" "$D/app/config.json"
OUT="$(env CORESCOPE_DB="$D/data/meshcore.db" CORESCOPE_BACKUP_DIR="$D/data/backups" \
    CORESCOPE_SUPERVISORCTL="$STUB" CORESCOPE_HEALTH_URL="http://127.0.0.1:9/x" \
    CORESCOPE_CONFIG_CANDIDATES="$D/nope/config.json $D/app/config.json" \
    sh "$BACKUP_SH" 2>&1)"; RC=$?
BD="$D/data/backups/$(backups_in "$D/data/backups")"
assert_true "symlinked config: stored as a regular file" test -f "$BD/config.json" -a ! -L "$BD/config.json"
assert_true "symlinked config: contents copied" cmp -s "$D/data/config.json" "$BD/config.json"

new_env stale
mkdir -p "$D/data/backups/.in-progress-20250101T000000Z"
: > "$D/data/backups/.in-progress-20250101T000000Z/meshcore.db"
run_backup
assert_eq "stale in-progress: exit 0" "0" "$RC"
assert_true "stale in-progress: removed" test ! -e "$D/data/backups/.in-progress-20250101T000000Z"

new_env label
run_backup CORESCOPE_BACKUP_LABEL="v4.6.0 abc/def;rm"
case "$(backups_in "$D/data/backups")" in
    *_v4.6.0_abc_def_rm) pass ;;
    *) fail "label sanitised — got '$(backups_in "$D/data/backups")'" ;;
esac
new_env nolabel
run_backup
case "$(backups_in "$D/data/backups")" in
    *_unknown) pass ;;
    *) fail "label falls back to unknown — got '$(backups_in "$D/data/backups")'" ;;
esac

# ----- restore -----------------------------------------------------------------
new_env restore
run_backup CORESCOPE_BACKUP_LABEL=r1
NAME="$(backups_in "$D/data/backups")"
sqlite3 "$D/data/meshcore.db" "INSERT INTO transmissions (hash) VALUES ('after-backup')"
printf '{"port": 9999}\n' > "$D/data/config.json"

run_restore list
assert_eq "restore list: exit 0" "0" "$RC"
case "$OUT" in *"$NAME"*) pass ;; *) fail "restore list shows backup — got '$OUT'" ;; esac

: > "$CALLS"
OUT="$(env CORESCOPE_DB="$D/data/meshcore.db" CORESCOPE_CONFIG="$D/data/config.json" \
    CORESCOPE_BACKUP_DIR="$D/data/backups" CORESCOPE_SUPERVISORCTL="$STUB" FAKE_PID_RC=0 \
    sh "$RESTORE_SH" "$NAME" 2>&1)"; RC=$?
assert_eq "restore while running: refused" "2" "$RC"
assert_eq "restore while running: DB untouched" "4" \
    "$(sqlite3 "$D/data/meshcore.db" 'SELECT COUNT(*) FROM transmissions')"

run_restore nope-not-a-backup
assert_eq "restore unknown name: exit 2" "2" "$RC"

run_restore "$NAME"
assert_eq "restore: exit 0" "0" "$RC"
assert_eq "restore: DB contents from backup" "3" \
    "$(sqlite3 "$D/data/meshcore.db" 'SELECT COUNT(*) FROM transmissions')"
ASIDE="$(ls -1 "$D/data" | grep '^meshcore\.db\.pre-restore-' | head -1)"
assert_true "restore: previous DB kept aside" test -n "$ASIDE"
assert_eq "restore: aside copy has the newer row" "4" \
    "$(sqlite3 "$D/data/$ASIDE" 'SELECT COUNT(*) FROM transmissions')"
assert_true "restore: no stray -wal next to restored DB" test ! -e "$D/data/meshcore.db-wal"
assert_eq "restore: config untouched without --with-config" '{"port": 9999}' "$(cat "$D/data/config.json")"

# Config not in the data volume (production mounts it read-only from the
# host): refuse --with-config up front, before touching the DB.
mv "$D/data/config.json" "$D/config.json.parked"
sqlite3 "$D/data/meshcore.db" "INSERT INTO transmissions (hash) VALUES ('marker')"
run_restore "$NAME" --with-config
assert_eq "restore --with-config, no config in volume: refused" "2" "$RC"
case "$OUT" in *"on the host"*) pass ;; *) fail "refusal explains host-side config restore — got '$OUT'" ;; esac
assert_eq "restore --with-config refused: DB untouched" "4" \
    "$(sqlite3 "$D/data/meshcore.db" 'SELECT COUNT(*) FROM transmissions')"
mv "$D/config.json.parked" "$D/data/config.json"

run_restore "$NAME" --with-config
assert_eq "restore --with-config: exit 0" "0" "$RC"
assert_eq "restore --with-config: config restored" '{"port": 3000}' "$(cat "$D/data/config.json")"

# ----- documented Watchtower hook label is fail-closed -------------------------
# Watchtower only skips an update on exit 75; any other failure lets the update
# proceed WITHOUT a backup. Run the label command exactly as published in
# docs/backups.md against a missing, crashing, refusing and succeeding script.
LABEL_CMD="$(sed -n 's/.*lifecycle\.pre-update=\(.*\)"$/\1/p' "$REPO_ROOT/docs/backups.md" | head -1)"
assert_true "docs publish a pre-update label" test -n "$LABEL_CMD"
HOOKDIR="$TMP_ROOT/hook"
mkdir -p "$HOOKDIR"
run_label() { # $1 = script body or "missing"; prints exit code
    rm -f "$HOOKDIR/pre-update-backup.sh"
    if [ "$1" != "missing" ]; then
        printf '#!/bin/sh\n%s\n' "$1" > "$HOOKDIR/pre-update-backup.sh"
        chmod +x "$HOOKDIR/pre-update-backup.sh"
    fi
    sh -c "$(printf '%s' "$LABEL_CMD" | sed "s#/app/scripts#$HOOKDIR#g")" >/dev/null 2>&1
    echo $?
}
assert_eq "label: script missing (old image) -> skip" "75" "$(run_label missing)"
assert_eq "label: script crashes -> skip"             "75" "$(run_label 'exit 3')"
assert_eq "label: script refuses -> skip"             "75" "$(run_label 'exit 75')"
assert_eq "label: backup succeeds -> update"          "0"  "$(run_label 'exit 0')"

# ----- image wiring ------------------------------------------------------------
# The hook talks to supervisord over this socket; every config variant the
# entrypoint can pick must expose it or the hook can never stop the ingestor.
DEFAULT_URL="$(sed -n 's/^SUPERVISORCTL_DEFAULT_URL="\(.*\)"$/\1/p' "$BACKUP_SH")"
assert_eq "hook default socket URL" "unix:///var/run/supervisor.sock" "$DEFAULT_URL"
for conf in "$REPO_ROOT"/docker/supervisord-go*.conf; do
    n="$(basename "$conf")"
    assert_true "$n: [unix_http_server]" grep -q '^\[unix_http_server\]$' "$conf"
    assert_true "$n: socket path" grep -q '^file=/var/run/supervisor.sock$' "$conf"
    assert_true "$n: rpcinterface" grep -q '^\[rpcinterface:supervisor\]$' "$conf"
    assert_true "$n: ingestor program name" grep -q '^\[program:corescope-ingestor\]$' "$conf"
done
DF="$REPO_ROOT/Dockerfile"
assert_true "Dockerfile installs zstd" grep -Eq '^RUN apk add .*\bzstd\b' "$DF"
assert_true "Dockerfile ships backup hook" grep -q 'scripts/backup/pre-update-backup.sh' "$DF"
assert_true "Dockerfile ships restore script" grep -q 'scripts/backup/restore-backup.sh' "$DF"

echo "backup tests: $PASS passed, $FAIL failed"
[ "$FAIL" -eq 0 ]
