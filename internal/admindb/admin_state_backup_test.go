package admindb

// Finding 11 (PRO-1427): permanent admin/proposal state must survive a
// supported backup/restore round trip. manage.sh full backups covered the
// packet DB, config, theme and Caddyfile but silently omitted admin.db, and
// the region JSON export carries approved definitions only — proposals,
// revisions, comments, decisions and redaction tombstones had no backup path
// at all. These tests pin the Store-level contract the supported workflow
// must provide: a SQLite-consistent snapshot of the WHOLE admin state into a
// disposable file, restore into a clean data directory, integrity verification
// on reopen, and a failed or interrupted snapshot that never damages existing
// data. An empty-store schema reopen is explicitly NOT backup evidence: every
// row, actor label, timestamp and redaction mask below must round-trip exactly.

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

type adminStateSnapshotCounts struct {
	Admins         int64
	Sessions       int64
	Regions        int64
	HashRegions    int64
	Proposals      int64
	ProposalEvents int64
	SaveRevisions  int64
}

func countAdminStateRows(t *testing.T, db *sql.DB) adminStateSnapshotCounts {
	t.Helper()
	var counts adminStateSnapshotCounts
	tables := []struct {
		dst   *int64
		table string
	}{
		{&counts.Admins, "admins"},
		{&counts.Sessions, "admin_sessions"},
		{&counts.Regions, "regions"},
		{&counts.HashRegions, "hash_regions"},
		{&counts.Proposals, "hash_region_proposals"},
		{&counts.ProposalEvents, "hash_region_proposal_events"},
		{&counts.SaveRevisions, "hash_regions_save_revision"},
	}
	for _, entry := range tables {
		if err := db.QueryRow("SELECT COUNT(*) FROM " + entry.table).Scan(entry.dst); err != nil {
			t.Fatalf("count %s: %v", entry.table, err)
		}
	}
	return counts
}

func snapshotCountsFromStore(t *testing.T, store *Store) adminStateSnapshotCounts {
	t.Helper()
	counts := countAdminStateRows(t, store.db)
	if counts.Proposals == 0 || counts.ProposalEvents < 4 {
		t.Fatalf("populated-history fixture missing: proposals=%d events=%d", counts.Proposals, counts.ProposalEvents)
	}
	return counts
}

func mustQueryAllStrings(t *testing.T, db *sql.DB, query string) []string {
	t.Helper()
	rows, err := db.Query(query)
	if err != nil {
		t.Fatalf("query %q: %v", query, err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			t.Fatalf("scan %q: %v", query, err)
		}
		values = append(values, value)
	}
	if err := rows.Err(); err != nil {
		t.Fatalf("rows %q: %v", query, err)
	}
	return values
}

func proposalRowDigests(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return mustQueryAllStrings(t, db,
		"SELECT id || '|' || name || '|' || parent_name || '|' || note || '|' || geometry_json || '|' || status || '|' || revision || '|' || note_redacted || '|' || submission_key_hash || '|' || created_at || '|' || updated_at FROM hash_region_proposals ORDER BY id")
}

func proposalEventRowDigests(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return mustQueryAllStrings(t, db,
		"SELECT id || '|' || proposal_id || '|' || revision || '|' || kind || '|' || actor_type || '|' || actor_id || '|' || actor_username || '|' || note || '|' || redacted || '|' || redaction_target || '|' || name || '|' || parent_name || '|' || geometry_json || '|' || created_at FROM hash_region_proposal_events ORDER BY id")
}

func adminRowDigests(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return mustQueryAllStrings(t, db,
		"SELECT id || '|' || username || '|' || password_hash || '|' || role || '|' || disabled || '|' || created_at FROM admins ORDER BY id")
}

func hashRegionRowDigests(t *testing.T, db *sql.DB) []string {
	t.Helper()
	return mustQueryAllStrings(t, db,
		"SELECT name || '|' || parent_name || '|' || description || '|' || color || '|' || geometry_json || '|' || created_at FROM hash_regions ORDER BY name")
}

// seedPopulatedAdminState writes every permanent record class a backup must
// preserve: an account (bcrypt password hash), a login session, approved and
// display regions, plus one proposal thread that was commented on, corrected,
// rejected with a reason, reopened, had its head note redacted, and then
// received a clean correction — so both redaction masks and their unmasked
// history snapshots coexist in the same thread.
func seedPopulatedAdminState(t *testing.T, store *Store) string {
	t.Helper()
	seedApprovedRegion(t, store)
	created, err := store.CreateAdmin("backup-admin", "correct horse battery staple", RoleAdmin, nil)
	if err != nil {
		t.Fatalf("create admin account: %v", err)
	}
	sessionToken, _, err := store.CreateSession(created.ID)
	if err != nil || strings.TrimSpace(sessionToken) == "" {
		t.Fatalf("create login session: %v", err)
	}
	if err := store.ReplaceRegions(map[string]string{"ZZZ": "Backup Display Region"}); err != nil {
		t.Fatalf("create display region: %v", err)
	}

	proposal, err := store.RecordHashRegionProposal("#backup-history", "#parent-region", proposalNote, proposalGeometry, visitorToken)
	if err != nil {
		t.Fatalf("record proposal: %v", err)
	}
	id := proposal.ProposalID
	if err := store.AddHashRegionProposalComment(id, 1, "boundary matches the survey", 7, "admin-one"); err != nil {
		t.Fatalf("admin comment: %v", err)
	}
	if _, err := store.ReviseHashRegionProposal(id, 1, "#backup-history", "#parent-region", "corrected note", correctedGeometry, 7, "admin-one"); err != nil {
		t.Fatalf("admin correction: %v", err)
	}
	if _, err := store.RejectHashRegionProposal(id, 2, rejectionReason, 8, "admin-two"); err != nil {
		t.Fatalf("rejection with reason: %v", err)
	}
	if _, err := store.ReopenHashRegionProposal(id, 2, 8, "admin-two"); err != nil {
		t.Fatalf("reopen: %v", err)
	}
	// Head redaction participates in conflict handling (finding 5): masking
	// the live note advances the revision, so the correction below targets
	// the post-mask revision and the pre-mask correction would conflict.
	if err := store.RedactHashRegionProposalNote(id, 2, "visitor note contained an email address", 7, "admin-one"); err != nil {
		t.Fatalf("head redaction: %v", err)
	}
	if _, err := store.ReviseHashRegionProposal(id, 3, "#backup-history", "#parent-region", "clean replacement note", correctedGeometry, 8, "admin-two"); err != nil {
		t.Fatalf("clean correction after redaction: %v", err)
	}
	return sessionToken
}

func openRawAdminDB(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	t.Cleanup(func() { db.Close() })
	if err := db.Ping(); err != nil {
		t.Fatalf("ping %s: %v", path, err)
	}
	return db
}

func proposalIDFromDigests(t *testing.T, digests []string) int64 {
	t.Helper()
	if len(digests) != 1 {
		t.Fatalf("expected exactly one proposal thread, got %d", len(digests))
	}
	var id int64
	if _, err := fmt.Sscanf(digests[0], "%d|", &id); err != nil {
		t.Fatalf("parse proposal digest: %v", err)
	}
	return id
}

func TestBackupAdminStateRoundTripsPopulatedHistory(t *testing.T) {
	store := openTestStore(t)
	sessionToken := seedPopulatedAdminState(t, store)
	sourceCounts := snapshotCountsFromStore(t, store)

	snapshotPath := filepath.Join(t.TempDir(), "admin-snapshot.db")
	if err := store.BackupAdminState(snapshotPath); err != nil {
		t.Fatalf("backup admin state: %v", err)
	}
	if _, err := os.Stat(snapshotPath); err != nil {
		t.Fatalf("snapshot file missing: %v", err)
	}

	snapshot := openRawAdminDB(t, snapshotPath)
	if got := countAdminStateRows(t, snapshot); got != sourceCounts {
		t.Fatalf("snapshot lost records: source=%+v snapshot=%+v", sourceCounts, got)
	}
	source := store.db
	for _, check := range []struct {
		label   string
		query   func(*testing.T, *sql.DB) []string
		minRows int
	}{
		{"proposal rows", proposalRowDigests, 1},
		{"proposal event rows", proposalEventRowDigests, 4},
		{"admin account rows", adminRowDigests, 1},
		{"approved region rows", hashRegionRowDigests, 2},
	} {
		want := check.query(t, source)
		got := check.query(t, snapshot)
		if len(want) < check.minRows {
			t.Fatalf("fixture too thin for %s: %d rows", check.label, len(want))
		}
		if strings.Join(want, "\n") != strings.Join(got, "\n") {
			t.Fatalf("%s changed in the snapshot:\nsource=%v\nsnapshot=%v", check.label, want, got)
		}
	}

	restoreDir := t.TempDir()
	restorePath := filepath.Join(restoreDir, "admin.db")
	if err := RestoreAdminStateBackup(snapshotPath, restorePath); err != nil {
		t.Fatalf("restore into clean data dir: %v", err)
	}
	restoredStore, err := Open(restorePath)
	if err != nil {
		t.Fatalf("reopen restored admin.db: %v", err)
	}
	defer restoredStore.Close()

	if got := countAdminStateRows(t, restoredStore.db); got != sourceCounts {
		t.Fatalf("restored store lost records: source=%+v restored=%+v", sourceCounts, got)
	}
	for _, check := range []struct {
		label string
		query func(*testing.T, *sql.DB) []string
	}{
		{"proposal rows", proposalRowDigests},
		{"proposal event rows", proposalEventRowDigests},
		{"admin account rows", adminRowDigests},
		{"approved region rows", hashRegionRowDigests},
	} {
		want := check.query(t, source)
		got := check.query(t, restoredStore.db)
		if strings.Join(want, "\n") != strings.Join(got, "\n") {
			t.Fatalf("%s changed across backup/restore:\nsource=%v\nrestored=%v", check.label, want, got)
		}
	}

	// The restored store must be readable through the real API, not just raw
	// SQL: the head shows the clean replacement with the mask cleared, while
	// the permanent history still carries the redaction tombstone, the
	// rejection reason, the original unmasked submitted snapshot and the
	// clean correction event.
	head := proposalHead(t, restoredStore, proposalIDFromDigests(t, proposalRowDigests(t, source)))
	if head.Note != "clean replacement note" || head.NoteRedacted {
		t.Fatalf("restored head lost the clean-correction state: %+v", head)
	}
	events, err := restoredStore.ListHashRegionProposalEvents(head.ProposalID, 200, 0)
	if err != nil || len(events) < 7 {
		t.Fatalf("restored history incomplete: %d events err=%v", len(events), err)
	}
	sawRedaction, sawRejectReason, sawOriginalUnmasked, sawCleanCorrection := false, false, false, false
	for _, event := range events {
		switch event.Kind {
		case "redaction":
			sawRedaction = event.Note == "visitor note contained an email address" && event.RedactionTargetID == 0
		case "reject":
			sawRejectReason = event.Note == rejectionReason
		case "submitted":
			sawOriginalUnmasked = event.Note == proposalNote && !event.Redacted && event.SnapshotGeometryJSON == proposalGeometry
		case "revision":
			sawCleanCorrection = sawCleanCorrection || event.Note == "clean replacement note"
		}
	}
	if !sawRedaction || !sawRejectReason || !sawOriginalUnmasked || !sawCleanCorrection {
		t.Fatalf("restored history lost permanent records: redaction=%v rejectReason=%v originalUnmasked=%v cleanCorrection=%v", sawRedaction, sawRejectReason, sawOriginalUnmasked, sawCleanCorrection)
	}

	if _, err := restoredStore.Authenticate("backup-admin", "correct horse battery staple"); err != nil {
		t.Fatalf("restored account must still authenticate: %v", err)
	}
	definitions, err := restoredStore.ListHashRegionDefinitions()
	if err != nil || len(definitions) != 2 {
		t.Fatalf("restored approved definitions: %d err=%v", len(definitions), err)
	}
	if session, err := restoredStore.ValidateSession(sessionToken); err != nil || session.ID == 0 {
		t.Fatalf("restored login session must still validate: %v", err)
	}
}

func TestBackupAdminStateFailsClosedWithoutDamagingExistingData(t *testing.T) {
	store := openTestStore(t)
	seedPopulatedAdminState(t, store)
	sourceCounts := snapshotCountsFromStore(t, store)
	before := proposalRowDigests(t, store.db)

	// A snapshot destination that cannot exist (missing parent directory)
	// must fail with an error — never a silent empty or partial file.
	badPath := filepath.Join(t.TempDir(), "missing-parent", "admin-snapshot.db")
	if err := store.BackupAdminState(badPath); err == nil {
		t.Fatalf("snapshot into a missing directory must fail, not produce an empty snapshot")
	}

	if after := proposalRowDigests(t, store.db); strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Fatalf("failed backup damaged existing admin state:\nbefore=%v\nafter=%v", before, after)
	}
	if got := countAdminStateRows(t, store.db); got != sourceCounts {
		t.Fatalf("failed backup changed row counts: before=%+v after=%+v", sourceCounts, got)
	}
	if _, err := os.Stat(badPath); err == nil {
		t.Fatalf("failed backup left a stray snapshot file behind")
	}

	// Restoring over an existing non-empty store must be refused unless the
	// destination is clean, so a mistaken restore cannot silently destroy a
	// live admin state.
	snapshotPath := filepath.Join(t.TempDir(), "admin-snapshot.db")
	if err := store.BackupAdminState(snapshotPath); err != nil {
		t.Fatalf("backup admin state: %v", err)
	}
	liveStore := openTestStore(t)
	seedApprovedRegion(t, liveStore)
	if err := RestoreAdminStateBackup(snapshotPath, liveStore.path); err == nil {
		t.Fatalf("restore onto a non-empty existing admin.db must be refused")
	}
	if defs, err := liveStore.ListHashRegionDefinitions(); err != nil || len(defs) != 2 {
		t.Fatalf("refused restore damaged the live store: %d defs err=%v", len(defs), err)
	}
}

func TestRestoreAdminStateBackupRejectsNonAdminSnapshot(t *testing.T) {
	restorePath := filepath.Join(t.TempDir(), "admin.db")
	unrelated := filepath.Join(t.TempDir(), "unrelated.db")
	db, err := sql.Open("sqlite", "file:"+unrelated)
	if err != nil {
		t.Fatalf("open unrelated db: %v", err)
	}
	if _, err := db.Exec("CREATE TABLE unrelated (id INTEGER PRIMARY KEY)"); err != nil {
		t.Fatalf("create unrelated table: %v", err)
	}
	// A populated but schema-incomplete database must also be refused, not
	// just an empty or header-invalid file.
	if _, err := db.Exec("INSERT INTO unrelated (id) VALUES (1)"); err != nil {
		t.Fatalf("populate unrelated table: %v", err)
	}
	db.Close()

	if err := RestoreAdminStateBackup(unrelated, restorePath); err == nil {
		t.Fatalf("restoring a database without the admin schema must fail")
	}
	if _, statErr := os.Stat(restorePath); statErr == nil {
		t.Fatalf("refused restore left a stray destination file behind")
	}

	// The same refusal rule protects a live store: restoring onto a non-empty
	// admin.db is refused unless the caller removes the live file first.
	liveDir := t.TempDir()
	livePath := filepath.Join(liveDir, "admin.db")
	liveStore, err := Open(livePath)
	if err != nil {
		t.Fatalf("open live store: %v", err)
	}
	seedApprovedRegion(t, liveStore)
	liveBefore := hashRegionRowDigests(t, liveStore.db)
	liveStore.Close()
	if err := RestoreAdminStateBackup(unrelated, livePath); err == nil {
		t.Fatalf("restore onto a non-empty existing admin.db must be refused")
	}
	reopened, err := Open(livePath)
	if err != nil {
		t.Fatalf("reopen live store after refused restore: %v", err)
	}
	defer reopened.Close()
	if after := hashRegionRowDigests(t, reopened.db); strings.Join(liveBefore, "\n") != strings.Join(after, "\n") {
		t.Fatalf("refused restore damaged the live store:\nbefore=%v\nafter=%v", liveBefore, after)
	}

	if err := RestoreAdminStateBackup(filepath.Join(t.TempDir(), "absent.db"), restorePath); err == nil {
		t.Fatalf("restoring from a missing snapshot must fail")
	}
}
