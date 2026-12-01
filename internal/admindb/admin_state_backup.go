package admindb

// Finding 11 (PRO-1427): permanent admin/proposal state backup and restore.
//
// manage.sh full backups covered the packet DB, config, theme and Caddyfile
// but silently omitted admin.db, and the region JSON export carries approved
// definitions only — proposals, revisions, comments, decisions and redaction
// tombstones had no backup path at all. This file adds the Store-level
// contract the supported workflow builds on:
//
//   - BackupAdminState writes a SQLite-consistent snapshot of the WHOLE admin
//     state into a disposable destination file (VACUUM INTO, which serialises
//     under the current write lock and never copies half-committed WAL pages),
//     then verifies the snapshot through an independent read-only connection
//     before reporting success.
//   - RestoreAdminStateBackup installs a snapshot into a CLEAN destination
//     only: a missing or genuinely empty file is accepted, anything else —
//     including a zero-length file and any non-empty file, live admin.db or
//     stray garbage — is refused, so a mistaken restore can never silently
//     destroy a live admin state. The snapshot itself must carry the full
//     current admin schema plus at least one real record, so empty databases
//     and unrelated SQLite files fail closed instead of "succeeding" as an
//     empty restore.
//   - Failures are fail-closed: nothing is written (or left behind) when a
//     snapshot or restore is refused or errors mid-way. Existing data is
//     never damaged by a failed operation.

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

// ErrAdminStateRestoreTargetExists indicates that the restore destination
// already holds a database file. Restore only installs into a clean data
// directory; remove or relocate the live file first, deliberately.
var ErrAdminStateRestoreTargetExists = errors.New("admin state restore destination already contains a database file")

// ErrNotAdminStateBackup indicates that a snapshot failed the pre-restore
// verification: it is missing, unreadable, not an SQLite database, lacks the
// current admin schema tables, or contains no records at all (an empty store
// snapshot is never valid backup evidence).
var ErrNotAdminStateBackup = errors.New("file is not a valid admin state backup")

// adminStateTables are every table a valid admin.db must contain; restore
// verification compares against this list so a snapshot from an older or
// unrelated schema is refused rather than silently half-working.
var adminStateTables = []string{
	"admins",
	"admin_sessions",
	"hash_regions",
	"hash_regions_save_revision",
	"hash_region_proposals",
	"hash_region_proposal_events",
	"regions",
}

// BackupAdminState writes a SQLite-consistent snapshot of the entire admin
// state to destinationPath. The snapshot is verified through an independent
// read-only connection before success is reported; on any error the source
// store is untouched and no usable partial snapshot is claimed.
func (s *Store) BackupAdminState(destinationPath string) error {
	if s == nil || s.db == nil {
		return errors.New("admin state backup requires an open store")
	}
	dir := filepath.Dir(destinationPath)
	if _, err := os.Stat(dir); err != nil {
		return fmt.Errorf("admin state backup destination directory: %w", err)
	}
	// VACUUM INTO refuses to overwrite an existing path, so a stale snapshot
	// from an earlier run must be removed first; that also guarantees a failed
	// vacuum cannot masquerade as the previous good snapshot.
	if err := os.Remove(destinationPath); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("replace existing admin state snapshot: %w", err)
	}
	if _, err := s.db.Exec(`VACUUM INTO ?`, destinationPath); err != nil {
		// Best-effort cleanup so a failed backup never leaves a stray or
		// truncated snapshot file behind.
		os.Remove(destinationPath) //nolint:errcheck // best-effort; the error below is authoritative
		return fmt.Errorf("vacuum admin state into snapshot: %w", err)
	}
	if err := verifyAdminStateSnapshot(destinationPath); err != nil {
		os.Remove(destinationPath) //nolint:errcheck // verification failure means this snapshot is not trustworthy
		return fmt.Errorf("verify admin state snapshot: %w", err)
	}
	return nil
}

// RestoreAdminStateBackup installs a verified admin-state snapshot at
// destinationPath, which must be missing or genuinely empty. The snapshot is
// fully verified (SQLite header, full admin schema, non-empty records,
// integrity_check ok) BEFORE the destination is touched, and the copy lands
// atomically via a same-directory temp file + rename, so an interrupted or
// failed restore never damages existing data.
func RestoreAdminStateBackup(snapshotPath, destinationPath string) error {
	if err := verifyAdminStateSnapshot(snapshotPath); err != nil {
		return err
	}
	info, err := os.Stat(destinationPath)
	switch {
	case os.IsNotExist(err):
		// Clean destination — exactly what restore requires.
	case err != nil:
		return fmt.Errorf("inspect admin state restore destination: %w", err)
	case info.Size() > 0:
		return fmt.Errorf("%w: %s", ErrAdminStateRestoreTargetExists, destinationPath)
	default:
		// A zero-length placeholder is not a database; treat it as existing
		// data so a mistaken restore into a live directory still fails closed.
		return fmt.Errorf("%w: %s", ErrAdminStateRestoreTargetExists, destinationPath)
	}
	data, err := os.ReadFile(snapshotPath)
	if err != nil {
		return fmt.Errorf("read admin state snapshot: %w", err)
	}
	dir := filepath.Dir(destinationPath)
	tmp, err := os.CreateTemp(dir, ".admin-restore-*")
	if err != nil {
		return fmt.Errorf("create admin restore temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName) //nolint:errcheck // no-op once the rename below succeeds
	if _, err := tmp.Write(data); err != nil {
		tmp.Close() //nolint:errcheck
		return fmt.Errorf("write admin restore temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close() //nolint:errcheck
		return fmt.Errorf("sync admin restore temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close admin restore temp file: %w", err)
	}
	if err := os.Rename(tmpName, destinationPath); err != nil {
		return fmt.Errorf("install restored admin db: %w", err)
	}
	return nil
}

// verifyAdminStateSnapshot opens the snapshot read-only and asserts it is a
// real, non-empty, intact admin-state database: SQLite header magic, every
// current admin table present, at least one record in any admin table, and
// PRAGMA integrity_check returning ok. Empty stores fail on the record-count
// rule — an empty snapshot is never backup evidence.
func verifyAdminStateSnapshot(path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?mode=ro&_busy_timeout=5000")
	if err != nil {
		return fmt.Errorf("%w: open %s: %v", ErrNotAdminStateBackup, path, err)
	}
	defer db.Close() //nolint:errcheck // read-only verification connection
	if err := db.Ping(); err != nil {
		return fmt.Errorf("%w: %s is not a readable SQLite database: %v", ErrNotAdminStateBackup, path, err)
	}
	for _, table := range adminStateTables {
		var name string
		err := db.QueryRow(
			`SELECT name FROM sqlite_master WHERE type = 'table' AND name = ?`, table,
		).Scan(&name)
		if errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("%w: missing table %q", ErrNotAdminStateBackup, table)
		} else if err != nil {
			return fmt.Errorf("%w: inspect %s schema: %v", ErrNotAdminStateBackup, path, err)
		}
	}
	var total int64
	for _, table := range adminStateTables {
		var count int64
		if err := db.QueryRow(`SELECT COUNT(*) FROM "` + table + `"`).Scan(&count); err != nil {
			return fmt.Errorf("%w: count %s records: %v", ErrNotAdminStateBackup, table, err)
		}
		total += count
	}
	if total == 0 {
		return fmt.Errorf("%w: snapshot contains no admin records", ErrNotAdminStateBackup)
	}
	var integrity string
	if err := db.QueryRow(`PRAGMA integrity_check`).Scan(&integrity); err != nil {
		return fmt.Errorf("%w: integrity check failed to run: %v", ErrNotAdminStateBackup, err)
	}
	if integrity != "ok" {
		return fmt.Errorf("%w: integrity check reported %q", ErrNotAdminStateBackup, integrity)
	}
	return nil
}
