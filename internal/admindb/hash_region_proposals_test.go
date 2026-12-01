package admindb

// Storage contract tests for visitor-proposed hash regions (issue PRO-1427).
// Proposal threads and their append-only review history live in admin.db
// beside the approved hash_regions table — never in meshcore.db — so the
// ingestor's read-only view (ListHashRegions) only ever sees APPROVED names:
// a pending or rejected proposal can never classify a packet.
import (
	"database/sql"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
)

const (
	proposalGeometry  = `{"type":"Polygon","coordinates":[[[0,0],[5,0],[5,5],[0,5],[0,0]]]}`
	correctedGeometry = `{"type":"Polygon","coordinates":[[[1,1],[6,1],[6,6],[1,6],[1,1]]]}`
	proposalNote      = "boundary copied from the county survey page"
	rejectionReason   = "boundary too coarse for transport scope"
	visitorToken      = "visitor-submission-token"
)

func TestRedactedOldSubmissionDoesNotHideReplacementReceipt(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)
	record := func(note string) (HashRegionProposal, error) {
		return store.RecordPublicHashRegionProposal("#visitor-region", "#parent-region", note, proposalGeometry, visitorToken)
	}
	old, err := record("original fixture note")
	if err != nil {
		t.Fatal(err)
	}
	events, err := store.ListHashRegionProposalEvents(old.ProposalID, 10, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("original event: %+v %v", events, err)
	}
	if _, err := store.RejectHashRegionProposal(old.ProposalID, old.Revision, rejectionReason, 7, "fixture admin"); err != nil {
		t.Fatal(err)
	}
	replacement, err := record("replacement fixture note")
	if err != nil || replacement.ProposalID == old.ProposalID {
		t.Fatalf("replacement must have a separate receipt: %+v %v", replacement, err)
	}
	if err := store.RedactHashRegionProposalEvent(events[0].ProposalEventID, "fixture redaction", 7, "fixture admin"); err != nil {
		t.Fatal(err)
	}
	retry, err := record("replacement fixture note")
	if err != nil || retry != replacement {
		t.Errorf("replacement retry must retain its complete original receipt: %+v want %+v, err %v", retry, replacement, err)
	}
	for _, note := range []string{"original fixture note", "unmatched fixture note"} {
		if _, err := record(note); !errors.Is(err, ErrProposalRetryUnverifiable) {
			t.Errorf("unverifiable retry must conflict: %v", err)
		}
	}
	count, err := store.CountHashRegionProposals()
	if err != nil || count != 2 {
		t.Fatalf("retries must not create threads: %d %v", count, err)
	}
	for _, id := range []int64{old.ProposalID, replacement.ProposalID} {
		events, err := store.CountHashRegionProposalEvents(id)
		want := int64(1)
		if id == old.ProposalID {
			want = 3
		}
		if err != nil || events != want {
			t.Errorf("retries must not add events to %d: %d %v", id, events, err)
		}
	}
}

// seedApprovedRegion writes the approved set a visitor proposal is reviewed
// against: one sibling name plus the parent a child may select.
func seedApprovedRegion(t *testing.T, store *Store) {
	t.Helper()
	seed := []HashRegionDefinition{
		{Name: "#approved-region", ParentName: "", Description: "approved", Color: "", GeometryJSON: proposalGeometry},
		{Name: "#parent-region", ParentName: "", Description: "approved parent", Color: "", GeometryJSON: proposalGeometry},
	}
	if err := store.ReplaceHashRegionDefinitions(seed); err != nil {
		t.Fatalf("seed approved hash regions: %v", err)
	}
}

// proposalHead reads one thread's live candidate, failing the test if the
// thread is gone.
func proposalHead(t *testing.T, store *Store, proposalID int64) HashRegionProposal {
	t.Helper()
	head, err := store.GetHashRegionProposal(proposalID)
	if err != nil {
		t.Fatalf("read proposal head: %v", err)
	}
	return head
}

// pendingCount backs the admin queue's pending badge.
func pendingCount(t *testing.T, store *Store) int64 {
	t.Helper()
	count, err := store.CountPendingHashRegionProposals()
	if err != nil {
		t.Fatalf("count pending proposals: %v", err)
	}
	return count
}

// historyKinds returns one thread's event kinds in stored order.
func historyKinds(t *testing.T, store *Store, proposalID int64) []string {
	t.Helper()
	events, err := store.ListHashRegionProposalEvents(proposalID, 200, 0)
	if err != nil {
		t.Fatalf("read proposal history: %v", err)
	}
	kinds := make([]string, 0)
	for _, event := range events {
		kinds = append(kinds, event.Kind)
	}
	return kinds
}

// historyNote finds one history row's kind-determined note by kind.
func historyNote(t *testing.T, store *Store, proposalID int64, kind string) string {
	t.Helper()
	events, err := store.ListHashRegionProposalEvents(proposalID, 200, 0)
	if err != nil {
		t.Fatalf("read proposal history: %v", err)
	}
	for _, event := range events {
		if event.Kind == kind && !event.Redacted {
			return event.Note
		}
	}
	return ""
}

// containsName reports whether want appears in names.
func containsName(names []string, want string) bool {
	for _, name := range names {
		if name == want {
			return true
		}
	}
	return false
}

// countDefinitionsNamed counts approved rows for one name, which is how the
// approve-once gate is proven (a second approve must not publish a twin).
func countDefinitionsNamed(definitions []HashRegionDefinition, name string) int {
	found := 0
	for _, definition := range definitions {
		if definition.Name == name {
			found++
		}
	}
	return found
}

func TestHashRegionProposalSchemaIsIdempotent(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin.db")
	store, err := Open(path)
	if err != nil {
		t.Fatalf("first Open: %v", err)
	}
	store.Close()

	reopened, err := Open(path)
	if err != nil {
		t.Fatalf("second Open: %v", err)
	}
	defer reopened.Close()
	threads, err := reopened.CountHashRegionProposals()
	if err != nil || threads != 0 {
		t.Fatalf("proposal threads after reopen: got=%d err=%v", threads, err)
	}
	queue, err := reopened.ListPendingHashRegionProposals(10, 0)
	if err != nil || len(queue) != 0 {
		t.Fatalf("pending proposals after reopen: got=%d err=%v", len(queue), err)
	}
	if events, err := reopened.CountHashRegionProposalEvents(1); err != nil || events != 0 {
		t.Fatalf("proposal events after reopen: got=%d err=%v", events, err)
	}
}

func TestHashRegionProposalSchemaMigratesLegacyAdminDB(t *testing.T) {
	path := filepath.Join(t.TempDir(), "admin.db")
	legacy, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open legacy DB: %v", err)
	}
	if _, err := legacy.Exec(`CREATE TABLE admins (id INTEGER PRIMARY KEY AUTOINCREMENT, username TEXT NOT NULL, password_hash TEXT NOT NULL, role TEXT NOT NULL, disabled INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL, created_by INTEGER)`); err != nil {
		t.Fatalf("seed legacy admins: %v", err)
	}
	if _, err := legacy.Exec(`CREATE TABLE hash_regions (name TEXT PRIMARY KEY, created_at TEXT NOT NULL)`); err != nil {
		t.Fatalf("seed legacy hash_regions: %v", err)
	}
	if _, err := legacy.Exec(`INSERT INTO hash_regions (name, created_at) VALUES ('#legacy', '2026-01-01T00:00:00Z')`); err != nil {
		t.Fatalf("seed legacy hash_region: %v", err)
	}
	if err := legacy.Close(); err != nil {
		t.Fatalf("close legacy DB: %v", err)
	}

	store, err := Open(path)
	if err != nil {
		t.Fatalf("Open migrated DB: %v", err)
	}
	defer store.Close()
	approved, err := store.ListHashRegions()
	if err != nil || !containsName(approved, "#legacy") {
		t.Fatalf("legacy approved region lost after migration: %v", approved)
	}
	proposal, err := store.RecordHashRegionProposal("#migrated", "", proposalNote, proposalGeometry, "key-migrated")
	if err != nil {
		t.Fatalf("record proposal on migrated DB: %v", err)
	}
	if proposal.ProposalID <= 0 || proposal.Revision != 1 || proposal.Status != "pending" {
		t.Fatalf("unexpected migrated proposal: %+v", proposal)
	}
	if events, err := store.CountHashRegionProposalEvents(proposal.ProposalID); err != nil || events != 1 {
		t.Fatalf("submission event on migrated DB: got=%d err=%v", events, err)
	}
	if _, err := store.ListHashRegionProposalRevisions(proposal.ProposalID); err != nil {
		t.Fatalf("revision read on migrated DB: %v", err)
	}
}

func TestRecordHashRegionProposalFirstReceiptIgnoresChangedHead(t *testing.T) {
	store := openTestStore(t)
	_, err := store.db.Exec(`CREATE TRIGGER mutate_proposal_head AFTER INSERT ON hash_region_proposal_events
		WHEN NEW.kind = 'submitted' BEGIN
		UPDATE hash_region_proposals SET name = '#changed', revision = 2, status = 'rejected' WHERE id = NEW.proposal_id;
		END`)
	if err != nil {
		t.Fatal(err)
	}
	got, err := store.RecordHashRegionProposal("#original", "", proposalNote, proposalGeometry, "receipt-key")
	if err != nil {
		t.Fatal(err)
	}
	if got.ProposalName != "#original" || got.Revision != 1 || got.Status != "pending" {
		t.Fatalf("first receipt reflects mutable head: %+v", got)
	}
}

func TestRecordHashRegionProposalReceiptTimestamps(t *testing.T) {
	store := openTestStore(t)
	first, err := store.RecordHashRegionProposal("#timestamp", "", proposalNote, proposalGeometry, "timestamp-key")
	if err != nil {
		t.Fatal(err)
	}
	var created, updated, eventCreated string
	err = store.db.QueryRow(`SELECT p.created_at, p.updated_at, e.created_at
		FROM hash_region_proposals p JOIN hash_region_proposal_events e ON e.proposal_id = p.id
		WHERE p.id = ? AND e.kind = 'submitted'`, first.ProposalID).Scan(&created, &updated, &eventCreated)
	if err != nil {
		t.Fatal(err)
	}
	persisted := proposalTimestamp(created)
	if persisted.IsZero() || created != updated || created != eventCreated {
		t.Fatalf("first submission timestamps not persisted equally: %q %q %q", created, updated, eventCreated)
	}
	if !first.SubmittedAt.Equal(persisted) || !first.UpdatedAt.Equal(persisted) {
		t.Errorf("first receipt timestamps: submitted=%v updated=%v, want persisted %v", first.SubmittedAt, first.UpdatedAt, persisted)
	}
	if _, err := store.db.Exec(`UPDATE hash_region_proposals SET updated_at = '2001-02-03T04:05:06Z' WHERE id = ?`, first.ProposalID); err != nil {
		t.Fatal(err)
	}
	replay, err := store.RecordHashRegionProposal("#timestamp", "", proposalNote, proposalGeometry, "timestamp-key")
	if err != nil {
		t.Fatal(err)
	}
	if replay.ProposalID != first.ProposalID || !replay.SubmittedAt.Equal(persisted) || !replay.UpdatedAt.Equal(persisted) {
		t.Errorf("replay timestamps: %+v, want original persisted %v", replay, persisted)
	}

	// Older RFC3339 values may include fractional seconds and an offset.
	legacy := "2020-02-03T04:05:06.123456789+02:30"
	if _, err := store.db.Exec(`UPDATE hash_region_proposal_events SET created_at = ? WHERE proposal_id = ? AND kind = 'submitted'`, legacy, first.ProposalID); err != nil {
		t.Fatal(err)
	}
	replay, err = store.RecordHashRegionProposal("#timestamp", "", proposalNote, proposalGeometry, "timestamp-key")
	if err != nil {
		t.Fatal(err)
	}
	legacyTime := proposalTimestamp(legacy)
	if legacyTime.IsZero() || !replay.SubmittedAt.Equal(legacyTime) || !replay.UpdatedAt.Equal(legacyTime) {
		t.Errorf("legacy replay timestamps: %+v, want event timestamp %v", replay, legacyTime)
	}
}

func TestRecordHashRegionProposalReceiptLookupError(t *testing.T) {
	store := openTestStore(t)
	if _, err := store.db.Exec("DROP TABLE hash_region_proposal_events"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.RecordHashRegionProposal("#original", "", proposalNote, proposalGeometry, "receipt-key"); err == nil {
		t.Fatal("receipt lookup failure must not create a proposal")
	}
}

func TestRecordHashRegionProposalKeepsOriginalSubmission(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)
	proposal, err := store.RecordHashRegionProposal("#visitor-region", "#parent-region", proposalNote, proposalGeometry, visitorToken)
	if err != nil {
		t.Fatalf("record proposal: %v", err)
	}
	if proposal.ProposalID <= 0 || proposal.ProposalName != "#visitor-region" || proposal.ParentName != "#parent-region" {
		t.Fatalf("submitted identity not preserved: %+v", proposal)
	}
	if proposal.Note != proposalNote || proposal.GeometryJSON != proposalGeometry || proposal.Status != "pending" || proposal.Revision != 1 {
		t.Fatalf("submitted candidate not preserved: %+v", proposal)
	}

	revisions, err := store.ListHashRegionProposalRevisions(proposal.ProposalID)
	if err != nil || len(revisions) != 1 || revisions[0].GeometryJSON != proposalGeometry {
		t.Fatalf("original submission must be the first version: got=%d err=%v", len(revisions), err)
	}

	events, err := store.ListHashRegionProposalEvents(proposal.ProposalID, 200, 0)
	if err != nil || len(events) != 1 {
		t.Fatalf("submission event: got=%d err=%v", len(events), err)
	}
	submitted := events[0]
	if submitted.Kind != "submitted" || submitted.Redacted || submitted.ActorType != "visitor" || submitted.ActorID != 0 {
		t.Fatalf("visitor submission must stay attributed to the visitor, not an admin: %+v", submitted)
	}
	if submitted.ActorLabel != "" || submitted.SnapshotName != "#visitor-region" || submitted.SnapshotGeometryJSON != proposalGeometry {
		t.Fatalf("submission snapshot lost: %+v", submitted)
	}

	queue, err := store.ListPendingHashRegionProposals(10, 0)
	if err != nil || len(queue) != 1 || queue[0].ProposalID != proposal.ProposalID {
		t.Fatalf("pending queue: got=%v err=%v", queue, err)
	}
	if pendingCount(t, store) != 1 {
		t.Fatalf("pending count after one submission: got=%d", pendingCount(t, store))
	}

	again, err := store.RecordHashRegionProposal("#visitor-region", "#parent-region", proposalNote, proposalGeometry, visitorToken)
	if err != nil || again.ProposalID != proposal.ProposalID || again.Revision != 1 {
		t.Fatalf("double-clicked submission minted a second candidate: %+v err=%v", again, err)
	}
	if pendingCount(t, store) != 1 {
		t.Fatalf("idempotent resubmission changed pending count: got=%d", pendingCount(t, store))
	}

	second, err := store.RecordHashRegionProposal("#visitor-region", "", proposalNote, proposalGeometry, "second-token")
	if err != ErrProposalNameTaken || second.ProposalID != 0 {
		t.Fatalf("pending name must block a different visitor: got=%+v err=%v", second, err)
	}
	if pendingCount(t, store) != 1 {
		t.Fatalf("rejected duplicate submission changed pending count: got=%d", pendingCount(t, store))
	}

	var digest string
	if err := store.db.QueryRow("SELECT submission_key_hash FROM hash_region_proposals WHERE id = ?", proposal.ProposalID).Scan(&digest); err != nil {
		t.Fatalf("read submission key: %v", err)
	}
	if digest == "" || len(digest) != 64 || digest == visitorToken || strings.Contains(digest, visitorToken) {
		t.Fatalf("raw client token must never be stored: %q", digest)
	}
	if historyNote(t, store, proposal.ProposalID, "submitted") != proposalNote {
		t.Fatalf("submitted note lost from history")
	}
}

func TestHashRegionProposalNameConflictsAndReuse(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)

	taken, err := store.RecordHashRegionProposal("#approved-region", "", proposalNote, proposalGeometry, "key-a")
	if err != ErrProposalNameTaken || taken.ProposalID != 0 {
		t.Fatalf("approved names stay reserved for visitors: got=%+v err=%v", taken, err)
	}

	proposal, err := store.RecordHashRegionProposal("#fresh", "#approved-region", proposalNote, proposalGeometry, "key-b")
	if err != nil || proposal.Revision != 1 {
		t.Fatalf("propose beside an approved name: %v", err)
	}
	rejected, err := store.RejectHashRegionProposal(proposal.ProposalID, 1, rejectionReason, 7, "admin-one")
	if err != nil || rejected.Status != "rejected" {
		t.Fatalf("reject a pending proposal: %+v err=%v", rejected, err)
	}
	if pendingCount(t, store) != 0 {
		t.Fatalf("rejected proposal stayed pending")
	}
	if kinds := historyKinds(t, store, proposal.ProposalID); len(kinds) != 2 || kinds[0] != "submitted" || kinds[1] != "reject" {
		t.Fatalf("rejection must append to history: got=%v", kinds)
	}
	if historyNote(t, store, proposal.ProposalID, "reject") != rejectionReason {
		t.Fatalf("administrator-written rejection reason must be preserved")
	}

	reused, err := store.RecordHashRegionProposal("#fresh", "", proposalNote, proposalGeometry, "key-c")
	if err != nil || reused.ProposalID != proposal.ProposalID+1 || reused.Revision != 1 {
		t.Fatalf("a rejected name must be proposable again: got=%+v err=%v", reused, err)
	}
	if pendingCount(t, store) != 1 {
		t.Fatalf("pending count after reuse: got=%d", pendingCount(t, store))
	}
	blocked, err := store.RecordHashRegionProposal("#fresh", "", proposalNote, proposalGeometry, "key-d")
	if err != ErrProposalNameTaken || blocked.ProposalID != 0 {
		t.Fatalf("pending name must block another visitor: got=%+v err=%v", blocked, err)
	}
	threads, err := store.CountHashRegionProposals()
	if err != nil || threads != 2 {
		t.Fatalf("proposal threads retained: got=%d err=%v", threads, err)
	}

	missing, err := store.GetHashRegionProposal(9999)
	if err != ErrProposalMissing || missing.ProposalID != 0 {
		t.Fatalf("unknown thread: got=%+v err=%v", missing, err)
	}
}

// definitionNamed returns the approved row for name, or a zero definition.
func definitionNamed(t *testing.T, store *Store, name string) HashRegionDefinition {
	t.Helper()
	definitions, err := store.ListHashRegionDefinitions()
	if err != nil {
		t.Fatalf("read approved definitions: %v", err)
	}
	for _, definition := range definitions {
		if definition.Name == name {
			return definition
		}
	}
	return HashRegionDefinition{}
}

func TestApproveHashRegionProposalPublishesAtomically(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)
	proposal, err := store.RecordHashRegionProposal("#visitor-region", "#parent-region", proposalNote, proposalGeometry, "key-approve")
	if err != nil {
		t.Fatalf("record proposal: %v", err)
	}

	approved, err := store.ApproveHashRegionProposal(proposal.ProposalID, 1, 100, "admin-one")
	if err != nil || approved.Status != "approved" {
		t.Fatalf("approve a pending proposal: %+v err=%v", approved, err)
	}

	want := HashRegionDefinition{Name: "#visitor-region", ParentName: "#parent-region", Description: "", Color: "", GeometryJSON: proposalGeometry}
	if published := definitionNamed(t, store, "#visitor-region"); published != want {
		t.Fatalf("approved definition: got=%#v want=%#v", published, want)
	}
	approvedNames, err := store.ListHashRegions()
	if err != nil || !containsName(approvedNames, "#visitor-region") {
		t.Fatalf("approved name must join the ingestor's hash-region set: %v", approvedNames)
	}
	if pendingCount(t, store) != 0 {
		t.Fatalf("approved proposal stayed in the pending queue")
	}
	if kinds := historyKinds(t, store, proposal.ProposalID); len(kinds) != 2 || kinds[1] != "approve" {
		t.Fatalf("approval event missing from history: got=%v", kinds)
	}
	events, err := store.ListHashRegionProposalEvents(proposal.ProposalID, 200, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("approval history rows: got=%d err=%v", len(events), err)
	}
	decision := events[1]
	if decision.Kind != "approve" || decision.ActorType != "admin" || decision.ActorID != 100 || decision.ActorLabel != "admin-one" {
		t.Fatalf("approval must record the deciding administrator: %+v", decision)
	}
	if decision.SnapshotName != "#visitor-region" || decision.SnapshotGeometryJSON != proposalGeometry || decision.RedactionTargetID != 0 {
		t.Fatalf("approval snapshot lost: %+v", decision)
	}

	second, err := store.ApproveHashRegionProposal(proposal.ProposalID, 1, 101, "admin-two")
	if err != ErrProposalAlreadyDecided || second.ProposalID != 0 {
		t.Fatalf("approve-once gate: got=%+v err=%v", second, err)
	}
	definitions, err := store.ListHashRegionDefinitions()
	if err != nil || countDefinitionsNamed(definitions, "#visitor-region") != 1 {
		t.Fatalf("second approve published a twin definition: got=%d err=%v", countDefinitionsNamed(definitions, "#visitor-region"), err)
	}

	orphan, err := store.RecordHashRegionProposal("#orphan-region", "#missing-parent", proposalNote, proposalGeometry, "key-orphan")
	if err != nil {
		t.Fatalf("record child of an unknown parent: %v", err)
	}
	if _, err := store.ApproveHashRegionProposal(orphan.ProposalID, 1, 100, "admin-one"); err != ErrProposalParentUnapproved {
		t.Fatalf("approval must re-check the then-current parent: got %v", err)
	}
	head := proposalHead(t, store, orphan.ProposalID)
	if head.Status != "pending" || countDefinitionsNamed(definitions, "#orphan-region") != 0 {
		t.Fatalf("failed approval left a half-published candidate: head=%+v", head)
	}
	names, err := store.ListHashRegions()
	if err != nil || containsName(names, "#orphan-region") {
		t.Fatalf("failed approval leaked into the ingestor's set: %v", names)
	}
}

func TestApproveCorrectedProposalKeepsCandidateNotePrivate(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)
	proposal, err := store.RecordHashRegionProposal("#visitor-region", "#parent-region", proposalNote, proposalGeometry, "key-corrected-private")
	if err != nil {
		t.Fatal(err)
	}
	corrected, err := store.ReviseHashRegionProposal(proposal.ProposalID, proposal.Revision, "#visitor-region", "#parent-region", "private correction", correctedGeometry, 7, "admin-one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.ApproveHashRegionProposal(proposal.ProposalID, corrected.Revision, 7, "admin-one"); err != nil {
		t.Fatal(err)
	}
	want := HashRegionDefinition{Name: "#visitor-region", ParentName: "#parent-region", GeometryJSON: correctedGeometry}
	if got := definitionNamed(t, store, "#visitor-region"); got != want {
		t.Fatalf("approved corrected definition = %#v, want %#v", got, want)
	}
	revisions, err := store.ListHashRegionProposalRevisions(proposal.ProposalID)
	if err != nil || len(revisions) != 2 || revisions[0].Note != proposalNote || revisions[1].Note != "private correction" {
		t.Fatalf("private revision history = %+v, err = %v", revisions, err)
	}
}

func TestProposalModerationKeepsPermanentHistory(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)
	proposal, err := store.RecordHashRegionProposal("#visitor-region", "#parent-region", proposalNote, proposalGeometry, "key-moderate")
	if err != nil {
		t.Fatalf("record proposal: %v", err)
	}
	id := proposal.ProposalID

	if _, err := store.RejectHashRegionProposal(id, 1, "   ", 7, "admin-one"); err != ErrProposalReasonRequired {
		t.Fatalf("rejection without an administrator-written reason: got %v", err)
	}
	if head := proposalHead(t, store, id); head.Status != "pending" || head.Revision != 1 {
		t.Fatalf("refused rejection must not change the candidate: head=%+v", head)
	}
	if err := store.AddHashRegionProposalComment(id, 1, "shape looks plausible", 7, "admin-one"); err != nil {
		t.Fatalf("admin comment on the reviewed version: %v", err)
	}

	corrected, err := store.ReviseHashRegionProposal(id, 1, "#visitor-region", "#parent-region", "corrected note", correctedGeometry, 7, "admin-one")
	if err != nil || corrected.Revision != 2 || corrected.GeometryJSON != correctedGeometry {
		t.Fatalf("admin correction must create a new version: got=%+v err=%v", corrected, err)
	}
	if err := store.AddHashRegionProposalComment(id, 1, "written against the shape this admin never saw", 8, "admin-two"); err != ErrProposalStaleRevision {
		t.Fatalf("concurrent edit must conflict instead of losing work: got %v", err)
	}
	if _, err := store.RejectHashRegionProposal(id, 1, rejectionReason, 8, "admin-two"); err != ErrProposalStaleRevision {
		t.Fatalf("stale decision must conflict: got %v", err)
	}
	if err := store.AddHashRegionProposalComment(id, 2, "corrected shape is fine", 8, "admin-two"); err != nil {
		t.Fatalf("comment on the current version: %v", err)
	}

	rejected, err := store.RejectHashRegionProposal(id, 2, rejectionReason, 8, "admin-two")
	if err != nil || rejected.Status != "rejected" {
		t.Fatalf("reject the current version: got=%+v err=%v", rejected, err)
	}
	if pendingCount(t, store) != 0 {
		t.Fatalf("rejected proposal stayed pending")
	}
	reopened, err := store.ReopenHashRegionProposal(id, 2, 8, "admin-two")
	if err != nil || reopened.Status != "pending" || reopened.Revision != 2 {
		t.Fatalf("reopen a rejected thread: got=%+v err=%v", reopened, err)
	}
	if pendingCount(t, store) != 1 {
		t.Fatalf("reopened proposal must return to the queue: got=%d", pendingCount(t, store))
	}
	if kinds := historyKinds(t, store, id); len(kinds) != 6 || kinds[0] != "submitted" || kinds[3] != "comment" || kinds[4] != "reject" || kinds[5] != "reopen" {
		t.Fatalf("moderation history order: got=%v", kinds)
	}
	if historyNote(t, store, id, "reject") != rejectionReason {
		t.Fatalf("rejection reason lost after reopen")
	}
	revisions, err := store.ListHashRegionProposalRevisions(id)
	if err != nil || len(revisions) != 2 || revisions[0].GeometryJSON != proposalGeometry || revisions[1].GeometryJSON != correctedGeometry {
		t.Fatalf("every candidate version must survive: got=%d err=%v", len(revisions), err)
	}

	if err := store.RedactHashRegionProposalEvent(424242, "no such row", 7, "admin-one"); err != ErrProposalRedactionTargetMissing {
		t.Fatalf("redaction against an absent row: got %v", err)
	}
	events, err := store.ListHashRegionProposalEvents(id, 200, 0)
	if err != nil || len(events) != 6 {
		t.Fatalf("history before redaction: got=%d err=%v", len(events), err)
	}
	submissionID := events[0].ProposalEventID
	if err := store.RedactHashRegionProposalEvent(submissionID, "accidental personal note", 7, "admin-one"); err != nil {
		t.Fatalf("redact the submitted note: %v", err)
	}
	if kinds := historyKinds(t, store, id); len(kinds) != 7 || kinds[6] != "redaction" {
		t.Fatalf("redaction must append its own row: got=%v", kinds)
	}
	if err := store.RedactHashRegionProposalEvent(submissionID, "already masked", 7, "admin-one"); err != ErrProposalRedactionTargetMissing {
		t.Fatalf("second redaction of the same row: got %v", err)
	}
	masked, err := store.ListHashRegionProposalRevisions(id)
	if err != nil || len(masked) != 2 || masked[0].Note != "" || masked[0].Revision != 1 {
		t.Fatalf("redaction must mask content but never delete the version: got=%d err=%v", len(masked), err)
	}
	head := proposalHead(t, store, id)
	if head.NoteRedacted || head.Note != "corrected note" || head.Revision != 2 {
		t.Fatalf("masking an older version must not blank the live corrected note: head=%+v", head)
	}
	if masked[0].GeometryJSON != proposalGeometry || masked[1].Note != "corrected note" {
		t.Fatalf("masking must not erase the candidate snapshot of a version")
	}
	if historyNote(t, store, id, "submitted") != "" {
		t.Fatalf("masked submission note still readable in history")
	}
}

func TestProposalHeadNoteRedactionMasksTheQueue(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)
	proposal, err := store.RecordHashRegionProposal("#visitor-region", "#parent-region", proposalNote, proposalGeometry, "key-redact")
	if err != nil {
		t.Fatalf("record proposal: %v", err)
	}
	id := proposal.ProposalID

	if err := store.RedactHashRegionProposalNote(id, 9, "stale revision", 7, "admin-one"); err != ErrProposalStaleRevision {
		t.Fatalf("head redaction must re-check the live revision: got %v", err)
	}
	if err := store.RedactHashRegionProposalNote(id, 1, "accidental personal note", 7, "admin-one"); err != nil {
		t.Fatalf("redact the live head note: %v", err)
	}
	head := proposalHead(t, store, id)
	// PRO-1427 finding 5: masking live content participates in the revision/
	// conflict contract, so the head advances exactly one version.
	if !head.NoteRedacted || head.Note != "" || head.Revision != 2 || head.ProposalName != "#visitor-region" {
		t.Fatalf("head redaction must keep the thread intact and advance its revision: head=%+v", head)
	}
	events, err := store.ListHashRegionProposalEvents(id, 200, 0)
	if err != nil || len(events) != 2 {
		t.Fatalf("head redaction must append its tombstone row: got=%d err=%v", len(events), err)
	}
	tombstone := events[1]
	if tombstone.Kind != "redaction" || tombstone.RedactionTargetID != 0 || tombstone.Note != "accidental personal note" {
		t.Fatalf("head redaction tombstone: %+v", tombstone)
	}
	if tombstone.ActorType != "admin" || tombstone.ActorID != 7 || tombstone.ActorLabel != "admin-one" {
		t.Fatalf("head redaction must attribute the administrator: %+v", tombstone)
	}
	if tombstone.SnapshotName != "#visitor-region" || tombstone.SnapshotGeometryJSON != proposalGeometry {
		t.Fatalf("head redaction must keep the candidate snapshot: %+v", tombstone)
	}
	if err := store.RedactHashRegionProposalNote(id, 2, "nothing left to mask", 7, "admin-one"); err != ErrProposalRedactionTargetMissing {
		t.Fatalf("second head redaction: got %v", err)
	}

	approved, err := store.ApproveHashRegionProposal(id, 2, 100, "admin-one")
	if err != nil || approved.Status != "approved" {
		t.Fatalf("approve after head redaction: got=%+v err=%v", approved, err)
	}
	published := definitionNamed(t, store, "#visitor-region")
	if published.Description != "" || published.Name != "#visitor-region" || published.GeometryJSON != proposalGeometry {
		t.Fatalf("a masked note must never be published into the approved definition: got=%#v", published)
	}
	if historyNote(t, store, id, "submitted") != proposalNote {
		t.Fatalf("masking the live head must not erase the original submission record")
	}
	if err := store.RedactHashRegionProposalEvent(events[0].ProposalEventID, "mask the original submission too", 7, "admin-one"); err != nil {
		t.Fatalf("redact the original submission row: %v", err)
	}
	masked, err := store.ListHashRegionProposalRevisions(id)
	if err != nil || len(masked) != 1 || masked[0].Note != "" || masked[0].GeometryJSON != proposalGeometry {
		t.Fatalf("masked version must stay readable minus its note: got=%d err=%v", len(masked), err)
	}
	if kinds := historyKinds(t, store, id); len(kinds) != 4 {
		t.Fatalf("redaction rows are append-only: got=%v", kinds)
	}
}

func TestHashRegionProposalSubmissionCapsAreEnforced(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)

	oversized, err := store.RecordHashRegionProposal("#huge-region", "", proposalNote, strings.Repeat("{", proposalMaxGeometryBytes+1), "key-huge")
	if !errors.Is(err, ErrProposalLimitReached) || oversized.ProposalID != 0 {
		t.Fatalf("geometry byte cap must refuse an oversized candidate: got=%+v err=%v", oversized, err)
	}

	overNoted, err := store.RecordHashRegionProposal("#long-note-region", "", strings.Repeat("n", proposalMaxNoteRunes+1), proposalGeometry, "key-long-note")
	if err == nil || overNoted.ProposalID != 0 {
		t.Fatalf("note cap must refuse an unbounded free-text note: got=%+v err=%v", overNoted, err)
	}

	shapeless, err := store.RecordHashRegionProposal("#no-geometry-region", "", proposalNote, " ", "key-no-geometry")
	if err == nil || shapeless.ProposalID != 0 {
		t.Fatalf("a proposal without geometry must be refused: got=%+v err=%v", shapeless, err)
	}

	threads, err := store.CountHashRegionProposals()
	if err != nil || threads != 0 {
		t.Fatalf("refused submissions must not mint threads: got=%d err=%v", threads, err)
	}
	if pendingCount(t, store) != 0 {
		t.Fatalf("refused submissions must not stack the pending queue")
	}
	if err := store.AddHashRegionProposalComment(1, 1, " ", 7, "admin-one"); err == nil {
		t.Fatalf("blank admin comment must be refused")
	}
	if _, err := store.RejectHashRegionProposal(1, 1, strings.Repeat("r", proposalMaxReasonRunes+1), 7, "admin-one"); err == nil {
		t.Fatalf("rejection reason must stay inside the storage cap")
	}
}

func TestHashRegionProposalPendingCapacityIsBounded(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)

	names := make([]string, proposalMaxPendingThreads+1)
	for index, name := range names {
		name = fmt.Sprintf("#capped-%d", index)
		created, err := store.RecordHashRegionProposal(name, "", proposalNote, proposalGeometry, fmt.Sprintf("key-%d", index))
		atCapacity := index == proposalMaxPendingThreads
		if atCapacity {
			if !errors.Is(err, ErrProposalLimitReached) || created.ProposalID != 0 {
				t.Fatalf("pending capacity gate: got=%+v err=%v", created, err)
			}
			continue
		}
		if err != nil || created.ProposalID <= 0 {
			t.Fatalf("fill pending queue to capacity: got=%+v err=%v", created, err)
		}
	}

	if pendingCount(t, store) != proposalMaxPendingThreads {
		t.Fatalf("pending count at capacity: got=%d", pendingCount(t, store))
	}
	threads, err := store.CountHashRegionProposals()
	if err != nil || threads != proposalMaxPendingThreads {
		t.Fatalf("refused overflow thread must not be stored: got=%d err=%v", threads, err)
	}
	page, err := store.ListPendingHashRegionProposals(2000, 0)
	if err != nil || int64(len(page)) != proposalMaxQueuePage {
		t.Fatalf("queue page is clamped to the display cap: got=%d err=%v", len(page), err)
	}
	rest, err := store.ListPendingHashRegionProposals(2000, proposalMaxQueuePage)
	if err != nil || len(rest) != 0 {
		t.Fatalf("second queue page: got=%d err=%v", len(rest), err)
	}
	events, err := store.ListHashRegionProposalEvents(1, 200, 0)
	if err != nil || len(events) != 1 || events[0].Kind != "submitted" {
		t.Fatalf("submission history at capacity: got=%d err=%v", len(events), err)
	}
	if _, err := store.GetHashRegionProposal(proposalMaxPendingThreads + 1); err != ErrProposalMissing {
		t.Fatalf("overflow thread was stored: got %v", err)
	}
}

// TestDistinctSubmissionsShareOneKeyArePayloadBound (PRO-1427 finding 1)
// pins the payload-bound idempotency contract for visitor submissions. The
// browser reproduced a lost-response retry flow: a visitor submits one
// candidate, edits the name, and submits again while the client reuses its
// stored submission key. An idempotent replay must mean the EXACT same
// payload; a changed candidate may never be silently acknowledged as some
// other pending thread that merely shares the key.
func TestDistinctSubmissionsShareOneKeyArePayloadBound(t *testing.T) {
	store := openTestStore(t)
	seedApprovedRegion(t, store)

	first, err := store.RecordHashRegionProposal("#browser-first", "#parent-region", proposalNote, proposalGeometry, "shared-session-key")
	if err != nil || first.ProposalID <= 0 {
		t.Fatalf("first submission: %+v err=%v", first, err)
	}

	// Identical lost-response retry: same key, byte-identical payload.
	// This is the ONLY reuse the contract retains — exactly one record.
	retry, err := store.RecordHashRegionProposal("#browser-first", "#parent-region", proposalNote, proposalGeometry, "shared-session-key")
	if err != nil {
		t.Fatalf("identical retry failed: %v", err)
	}
	if retry.ProposalID != first.ProposalID || retry.ProposalName != "#browser-first" {
		t.Fatalf("identical retry must return the same thread: got=%+v want id=%d", retry, first.ProposalID)
	}

	// Edited candidate reuses the stale key (the reproduced browser flow):
	// a different name and geometry under the same key. It must NOT be
	// acknowledged as the untouched #browser-first thread.
	edited, err := store.RecordHashRegionProposal("#browser-second", "#parent-region", proposalNote, correctedGeometry, "shared-session-key")
	if err != nil {
		t.Fatalf("edited candidate under stale key: %v", err)
	}
	if edited.ProposalID == first.ProposalID || edited.ProposalName != "#browser-second" {
		t.Fatalf("changed payload was silently acknowledged as another thread: got id=%d name=%s want new thread #browser-second", edited.ProposalID, edited.ProposalName)
	}

	secondHead := proposalHead(t, store, edited.ProposalID)
	if secondHead.GeometryJSON != correctedGeometry || secondHead.Revision != 1 {
		t.Fatalf("edited candidate not stored as its own first version: %+v", secondHead)
	}
	firstHead := proposalHead(t, store, first.ProposalID)
	if firstHead.ProposalName != "#browser-first" || firstHead.GeometryJSON != proposalGeometry {
		t.Fatalf("identical-payload thread mutated by a different candidate: %+v", firstHead)
	}
	if pendingCount(t, store) != 2 {
		t.Fatalf("two distinct submissions must both be pending: got=%d", pendingCount(t, store))
	}

	// A private admin rename/reparent/revision of the FIRST thread must never
	// leak through a public replay of that very proposal's ORIGINAL submitted
	// payload and key. The visitor re-presents exactly what it submitted; the
	// acknowledgement must be the stable submission record for that thread —
	// its submitted name and first revision — never the mutable private
	// moderation head, and it must not mint a third thread. (Finding 1: the
	// live-head payload match returns nothing after a private revision, so a
	// naive replay collides on the pending-name rule or mints a duplicate.)
	if _, err := store.ReviseHashRegionProposal(first.ProposalID, 1, "#renamed-first", "#parent-region", "admin correction", proposalGeometry, 7, "admin-one"); err != nil {
		t.Fatalf("admin revise: %v", err)
	}
	replay, err := store.RecordHashRegionProposal("#browser-first", "#parent-region", proposalNote, proposalGeometry, "shared-session-key")
	if err != nil {
		t.Fatalf("replay of the privately-revised thread's original payload must be acknowledged, not rejected: %v", err)
	}
	if replay.ProposalID != first.ProposalID {
		t.Fatalf("original-payload replay minted a new thread instead of reusing the submitted one: got id=%d want id=%d", replay.ProposalID, first.ProposalID)
	}
	if replay.ProposalName != "#browser-first" || replay.Revision != 1 {
		t.Fatalf("public replay leaked private moderation state: got name=%s revision=%d want #browser-first revision 1", replay.ProposalName, replay.Revision)
	}
	if pendingCount(t, store) != 2 {
		t.Fatalf("replay minted or dropped a thread: got=%d", pendingCount(t, store))
	}
}
