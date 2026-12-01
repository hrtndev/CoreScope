package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"

	"github.com/meshcore-analyzer/admindb"
)

// PRO-1427 finding 7: correction and approval must apply the SAME canonical
// definition rules the ordinary admin editor enforces (routes.go
// normalizeHashRegionName, maxHashRegionNameLen, maxHashRegionEntries), not a
// proposal-only subset. A moderation path that only trims names lets raw
// unnormalized values into permanent history and publishes them straight into
// hash_regions, which is exactly how "corrected bay" (no '#') used to ship.

func TestCanonicalCorrectionNormalizesAndLimitsNames(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)

	longName := "#n" + strings.Repeat("o", maxHashRegionNameLen)
	stale := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, seeded.Revision, longName, barePolygonA()))
	if stale.Code != http.StatusBadRequest {
		t.Fatalf("over-length correction name: want 400, got %d: %s", stale.Code, stale.Body.String())
	}
	if !strings.Contains(stale.Body.String(), fmt.Sprintf("%d characters", maxHashRegionNameLen)) {
		t.Errorf("over-length refusal must name the canonical limit: %q", stale.Body.String())
	}
	untouched, readErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if readErr != nil {
		t.Fatalf("read thread after refused correction: %v", readErr)
	}
	if untouched.Revision != seeded.Revision || untouched.ProposalName != seeded.ProposalName {
		t.Errorf("a refused correction must leave the head untouched, got r%d %q",
			untouched.Revision, untouched.ProposalName)
	}

	corrected := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, seeded.Revision, "corrected bay", barePolygonA()))
	if corrected.Code != http.StatusOK {
		t.Fatalf("valid correction: want 200, got %d: %s", corrected.Code, corrected.Body.String())
	}
	updated := decodeModerationResult(t, corrected)
	if updated.ProposalName != "#corrected bay" {
		t.Errorf("correction must store the canonically normalized name, got %q", updated.ProposalName)
	}
	if updated.Revision != seeded.Revision+1 {
		t.Errorf("correction must land as a new version, got revision %d", updated.Revision)
	}
}

func TestCanonicalCorrectionRejectsNormalizedApprovedCollision(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)

	// The seeded approved set carries #coast; a correction to the unnormalized
	// spelling "coast" is the SAME canonical name and must conflict instead of
	// minting a pending thread that duplicates an approved region.
	collision := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, seeded.Revision, "coast", barePolygonA()))
	if collision.Code != http.StatusConflict {
		t.Fatalf("normalized approved-name collision: want 409, got %d: %s", collision.Code, collision.Body.String())
	}

	// A distinct name still corrects cleanly (self-collision must not fire).
	fresh := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, seeded.Revision, "#new bay", barePolygonB()))
	if fresh.Code != http.StatusOK {
		t.Fatalf("self-correction under the same name: want 200, got %d: %s", fresh.Code, fresh.Body.String())
	}
	if got := decodeModerationResult(t, fresh); got.Revision != seeded.Revision+1 {
		t.Errorf("clean correction must version the thread, got revision %d", got.Revision)
	}
}

func TestCanonicalApprovalEnforcesCapacityAtomically(t *testing.T) {
	srv := newTestAdminServer(t)
	definitions := make([]admindb.HashRegionDefinition, maxHashRegionEntries)
	for i := range definitions {
		definitions[i] = admindb.HashRegionDefinition{
			Name:         fmt.Sprintf("#region%03d", i),
			GeometryJSON: barePolygonB(),
		}
	}
	if err := srv.admin.ReplaceHashRegionDefinitions(definitions); err != nil {
		t.Fatalf("seed %d approved definitions: %v", maxHashRegionEntries, err)
	}
	proposed, recordErr := srv.admin.RecordHashRegionProposal("new bay", "", "at capacity", barePolygonA(), "visitor-one")
	if recordErr != nil {
		t.Fatalf("seed pending thread at capacity: %v", recordErr)
	}
	session, csrf := logModeratorIn(t, srv)

	approved := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/approve", srv.handleAdminProposalApprove,
		decisionPayload(proposed.ProposalID, proposed.Revision))
	if approved.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("approval at the %d-region cap: want 413, got %d: %s",
			maxHashRegionEntries, approved.Code, approved.Body.String())
	}

	// Atomicity: the refusal must not publish a definition, decide the thread,
	// or append an approval event.
	live, listErr := srv.admin.ListHashRegionDefinitions()
	if listErr != nil {
		t.Fatalf("list definitions after refused approval: %v", listErr)
	}
	for _, definition := range live {
		if definition.Name == "#new bay" {
			t.Fatalf("refused approval must publish nothing, but #new bay is in hash_regions")
		}
	}
	if len(live) != maxHashRegionEntries {
		t.Errorf("refused approval must leave the approved set untouched, got %d rows", len(live))
	}
	settled, readErr := srv.admin.GetHashRegionProposal(proposed.ProposalID)
	if readErr != nil {
		t.Fatalf("read thread after refused approval: %v", readErr)
	}
	if settled.Status != "pending" || settled.Revision != proposed.Revision {
		t.Errorf("refused approval must leave the thread pending at its revision, got %s r%d",
			settled.Status, settled.Revision)
	}
	history, historyErr := srv.admin.ListHashRegionProposalEvents(proposed.ProposalID, 50, 0)
	if historyErr != nil {
		t.Fatalf("read events after refused approval: %v", historyErr)
	}
	for _, event := range history {
		if event.Kind == "approve" {
			t.Errorf("refused approval must append no approve event: %+v", event)
		}
	}

	// One slot freed: the same approval now succeeds, proving the gate is the
	// capacity and not a permanent lockout.
	trimmed := definitions[:maxHashRegionEntries-1]
	if err := srv.admin.ReplaceHashRegionDefinitions(trimmed); err != nil {
		t.Fatalf("free one approved slot: %v", err)
	}
	retry := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/approve", srv.handleAdminProposalApprove,
		decisionPayload(proposed.ProposalID, proposed.Revision))
	if retry.Code != http.StatusOK {
		t.Fatalf("approval with a free slot: want 200, got %d: %s", retry.Code, retry.Body.String())
	}
	var published struct {
		ProposalName string `json:"proposalName"`
		Status       string `json:"status"`
	}
	if err := json.Unmarshal(retry.Body.Bytes(), &published); err != nil {
		t.Fatalf("decode approval: %v body: %s", err, retry.Body.String())
	}
	if published.ProposalName != "#new bay" || published.Status != "approved" {
		t.Errorf("approval below capacity must publish the normalized name, got %+v", published)
	}
}

// TestCanonicalReopenRejectsNameClaimedAfterRejection proves that reopening a
// rejected thread rechecks the canonical name rules in the SAME transaction:
// if an approved region or another pending thread claimed the name while this
// thread sat rejected, the reopen must conflict instead of stacking a second
// live candidate for one name — the same uniqueness invariant Record and
// Revise enforce.
func TestCanonicalReopenRejectsNameClaimedAfterRejection(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)

	rejectedW := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reject", srv.handleAdminProposalReject,
		rejectionPayload(seeded.ProposalID, seeded.Revision, "needs a redraw"))
	if rejectedW.Code != http.StatusOK {
		t.Fatalf("seed rejection: want 200, got %d: %s", rejectedW.Code, rejectedW.Body.String())
	}
	rejected := decodeModerationResult(t, rejectedW)

	// While rejected, the name is free: a fresh visitor thread claims it.
	claimant, claimErr := srv.admin.RecordHashRegionProposal(
		seeded.ProposalName, "", "claimed while rejected", barePolygonB(), "visitor-two")
	if claimErr != nil {
		t.Fatalf("second visitor claims the freed name: %v", claimErr)
	}

	reopened := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reopen", srv.handleAdminProposalReopen,
		decisionPayload(seeded.ProposalID, rejected.Revision))
	if reopened.Code != http.StatusConflict {
		t.Fatalf("reopen onto a name another pending thread holds: want 409, got %d: %s",
			reopened.Code, reopened.Body.String())
	}

	// Atomicity: the refused reopen leaves the thread rejected at its revision.
	settled, readErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if readErr != nil {
		t.Fatalf("read thread after refused reopen: %v", readErr)
	}
	if settled.Status != "rejected" || settled.Revision != rejected.Revision {
		t.Errorf("refused reopen must leave the thread rejected at its revision, got %s r%d",
			settled.Status, settled.Revision)
	}

	// The claim is later removed; the same reopen then succeeds, proving the
	// refusal is the live name claim and not a permanent lockout.
	if err := srv.admin.ReplaceHashRegionDefinitions(
		[]admindb.HashRegionDefinition{{Name: "#coast", GeometryJSON: barePolygonB()}}); err != nil {
		t.Fatalf("reseed approved set: %v", err)
	}
	// Dropping the claimant from pending requires a decision on it; reject it.
	rejectClaimW := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reject", srv.handleAdminProposalReject,
		rejectionPayload(claimant.ProposalID, claimant.Revision, "yielded the name"))
	if rejectClaimW.Code != http.StatusOK {
		t.Fatalf("reject the claimant: want 200, got %d: %s", rejectClaimW.Code, rejectClaimW.Body.String())
	}
	retry := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reopen", srv.handleAdminProposalReopen,
		decisionPayload(seeded.ProposalID, rejected.Revision))
	if retry.Code != http.StatusOK {
		t.Fatalf("reopen once the name frees: want 200, got %d: %s", retry.Code, retry.Body.String())
	}
	revived := decodeModerationResult(t, retry)
	if revived.Status != "pending" || revived.Revision != rejected.Revision {
		t.Errorf("successful reopen restores the same version, got %s r%d", revived.Status, revived.Revision)
	}
}

// TestCanonicalReopenRespectsPendingCapacity proves reopening cannot smuggle a
// thread back into an already-full pending queue: the 200-thread cap Record
// enforces must be rechecked inside the reopen transaction, or visitors plus
// admins can push the queue past its bound through the moderation door.
func TestCanonicalReopenRespectsPendingCapacity(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)

	rejectedW := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reject", srv.handleAdminProposalReject,
		rejectionPayload(seeded.ProposalID, seeded.Revision, "parked outside the queue"))
	if rejectedW.Code != http.StatusOK {
		t.Fatalf("seed rejection: want 200, got %d: %s", rejectedW.Code, rejectedW.Body.String())
	}
	rejected := decodeModerationResult(t, rejectedW)

	// Fill the pending queue to exactly its canonical cap. The store-side cap
	// is unexported, so it is mirrored here and pinned by an explicit probe:
	// one more than the mirror must already be refused at submission time,
	// which proves the fill loop stopped at the real bound.
	const pendingCap = 200
	probeOverflow, probeErr := srv.admin.RecordHashRegionProposal(
		"#cap-probe", "", "probe", barePolygonA(), "cap-probe")
	if probeErr != nil {
		t.Fatalf("seed cap probe: %v", probeErr)
	}
	// Pending math: the rejected seed does not count. Probe + fillers reach
	// exactly the cap while the probe is still pending, which the overflow
	// probe below pins; rejecting the probe keeps the queue AT the cap, so
	// the reopen faces a full queue and must be refused.
	for i := 0; i < pendingCap-1; i++ {
		name := fmt.Sprintf("#filler %03d", i)
		if _, fillErr := srv.admin.RecordHashRegionProposal(
			name, "", "filler", barePolygonA(), fmt.Sprintf("filler-%03d", i)); fillErr != nil {
			t.Fatalf("fill pending queue to %d: %v", i+2, fillErr)
		}
	}
	if _, overErr := srv.admin.RecordHashRegionProposal(
		"#cap-overflow", "", "overflow", barePolygonA(), "cap-overflow"); overErr == nil {
		t.Fatalf("pending cap mirror is wrong: a %dth thread was accepted (probe still pending)", pendingCap)
	}
	if _, dropErr := srv.admin.RejectHashRegionProposal(
		probeOverflow.ProposalID, probeOverflow.Revision, "probe released", 8, "admin-two"); dropErr != nil {
		t.Fatalf("release the cap probe: %v", dropErr)
	}
	// Releasing the probe freed one pending slot; refill it so the queue sits
	// at exactly the cap when the reopen is attempted. The overflow probe
	// above already pinned that Record refuses the (cap+1)-th thread, so this
	// insertion succeeding also proves the queue is genuinely at the bound.
	if _, refillErr := srv.admin.RecordHashRegionProposal(
		"#cap-refill", "", "refill", barePolygonA(), "cap-refill"); refillErr != nil {
		t.Fatalf("refill the freed pending slot: %v", refillErr)
	}

	reopened := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reopen", srv.handleAdminProposalReopen,
		decisionPayload(seeded.ProposalID, rejected.Revision))
	if reopened.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("reopen into a full pending queue: want 413, got %d: %s",
			reopened.Code, reopened.Body.String())
	}

	settled, readErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if readErr != nil {
		t.Fatalf("read thread after refused reopen: %v", readErr)
	}
	if settled.Status != "rejected" || settled.Revision != rejected.Revision {
		t.Errorf("refused reopen must leave the thread rejected at its revision, got %s r%d",
			settled.Status, settled.Revision)
	}

	// One pending slot freed by approving a filler: the same reopen succeeds.
	queueW := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if decodeQueuePage(t, queueW).PendingCount != pendingCap {
		t.Fatalf("queue must sit at its cap before retry, got %d",
			decodeQueuePage(t, queueW).PendingCount)
	}
	page := decodeQueuePage(t, queueW)
	if len(page.Proposals) == 0 {
		t.Fatalf("expected pending proposals in the queue page")
	}
	filler := page.Proposals[0]
	approveW := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/approve", srv.handleAdminProposalApprove,
		decisionPayload(filler.ProposalID, filler.Revision))
	if approveW.Code != http.StatusOK {
		t.Fatalf("approve one filler to free a slot: want 200, got %d: %s", approveW.Code, approveW.Body.String())
	}
	retry := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reopen", srv.handleAdminProposalReopen,
		decisionPayload(seeded.ProposalID, rejected.Revision))
	if retry.Code != http.StatusOK {
		t.Fatalf("reopen with a free pending slot: want 200, got %d: %s", retry.Code, retry.Body.String())
	}
	if decodeModerationResult(t, retry).Status != "pending" {
		t.Errorf("retry reopen must restore pending")
	}
}

// PRO-1427 finding 5: redaction must participate in revision/conflict
// handling. A head-note redaction masks the live candidate WITHOUT advancing
// its revision, so an admin who drafted a correction against the pre-redaction
// revision can still commit it: the stale correction silently reintroduces the
// masked sensitive note as a brand-new event, and the permanent record says the
// note was both masked and never masked. Redaction therefore has to move the
// thread's conflict baseline — a correction issued at the pre-redaction
// revision must 409 like any other concurrent change instead of resurrecting
// content an administrator already ordered removed.
func TestRedactionAdvancesRevisionSoStaleCorrectionConflicts(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)

	redacted := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/redact", srv.handleAdminProposalRedact,
		redactPayload(seeded.ProposalID, seeded.Revision, "visitor pasted an access token"))
	if redacted.Code != http.StatusOK {
		t.Fatalf("head-note redaction: want 200, got %d: %s", redacted.Code, redacted.Body.String())
	}

	headAfter, readErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if readErr != nil {
		t.Fatalf("read thread after redaction: %v", readErr)
	}
	if !headAfter.NoteRedacted || headAfter.Note != "" {
		t.Fatalf("redaction must mask the live note, got %q flag=%v", headAfter.Note, headAfter.NoteRedacted)
	}
	if headAfter.Revision != seeded.Revision+1 {
		t.Fatalf("redaction must advance the revision so stale drafts conflict, got r%d (was r%d)",
			headAfter.Revision, seeded.Revision)
	}

	// The draft correction was written against the PRE-redaction revision and
	// carries a clean replacement note. It must conflict, not slip through.
	stale := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, seeded.Revision, "corrected bay", barePolygonA()))
	if stale.Code != http.StatusConflict {
		t.Fatalf("correction at the pre-redaction revision: want 409, got %d: %s",
			stale.Code, stale.Body.String())
	}
	if !strings.Contains(stale.Body.String(), "changed concurrently") {
		t.Errorf("conflict must name the concurrent change: %q", stale.Body.String())
	}
	afterStale, afterErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if afterErr != nil {
		t.Fatalf("read thread after refused correction: %v", afterErr)
	}
	if afterStale.Note != "" || !afterStale.NoteRedacted {
		t.Errorf("refused stale correction must not restore masked content, got note=%q flag=%v",
			afterStale.Note, afterStale.NoteRedacted)
	}

	// Re-reading the thread and correcting at the CURRENT revision succeeds —
	// redaction conflicts stale work, it does not freeze the thread.
	fresh := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		reviseWithNotePayload(seeded.ProposalID, headAfter.Revision, "corrected bay",
			"clean replacement note", barePolygonA()))
	if fresh.Code != http.StatusOK {
		t.Fatalf("correction at the post-redaction revision: want 200, got %d: %s",
			fresh.Code, fresh.Body.String())
	}
	updated := decodeModerationResult(t, fresh)
	if updated.Revision != headAfter.Revision+1 {
		t.Errorf("fresh correction must land as a new version, got r%d", updated.Revision)
	}
	corrected, corrErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if corrErr != nil {
		t.Fatalf("read thread after fresh correction: %v", corrErr)
	}
	if corrected.Note != "clean replacement note" {
		t.Errorf("clean replacement must persist its fresh note, got %q", corrected.Note)
	}
	if corrected.NoteRedacted {
		t.Errorf("clean replacement at the post-redaction revision must clear note_redacted, got flag=true")
	}
}

// PRO-1427 finding 5 (event door): masking the event that IS the live head
// must move the same conflict baseline as a head redaction. Otherwise a
// correction drafted before the mask still succeeds at the old revision and
// republishes the sensitive text the mask just removed from history.
func TestEventRedactionOfHeadAdvancesRevision(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)

	events, eventErr := srv.admin.ListHashRegionProposalEvents(seeded.ProposalID, 10, 0)
	if eventErr != nil {
		t.Fatalf("list seeded events: %v", eventErr)
	}
	var submittedEventID int64
	for _, event := range events {
		if event.Kind == "submitted" {
			submittedEventID = event.ProposalEventID
		}
	}
	if submittedEventID == 0 {
		t.Fatalf("seeded thread must carry a submitted event")
	}

	masked := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/redact-event", srv.handleAdminProposalEventRedact,
		eventRedactPayload(seeded.ProposalID, seeded.Revision, submittedEventID, "visitor note contained an email address"))
	if masked.Code != http.StatusOK {
		t.Fatalf("event redaction: want 200, got %d: %s", masked.Code, masked.Body.String())
	}

	headAfter, readErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if readErr != nil {
		t.Fatalf("read thread after event redaction: %v", readErr)
	}
	if headAfter.Revision != seeded.Revision+1 {
		t.Fatalf("redacting the head event must advance the revision, got r%d (was r%d)",
			headAfter.Revision, seeded.Revision)
	}

	stale := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, seeded.Revision, "corrected bay", barePolygonA()))
	if stale.Code != http.StatusConflict {
		t.Fatalf("correction at the pre-mask revision: want 409, got %d: %s",
			stale.Code, stale.Body.String())
	}

	// Masking a NON-head event (a comment) must NOT touch the head revision —
	// only redaction that rewrites live content participates in conflicts.
	commentW := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/comment", srv.handleAdminProposalComment,
		commentPayload(seeded.ProposalID, headAfter.Revision, "noting the leak"))
	if commentW.Code != http.StatusOK {
		t.Fatalf("seed comment: want 200, got %d: %s", commentW.Code, commentW.Body.String())
	}
	allEvents, listErr := srv.admin.ListHashRegionProposalEvents(seeded.ProposalID, 50, 0)
	if listErr != nil {
		t.Fatalf("list events after comment: %v", listErr)
	}
	var commentEventID int64
	for _, event := range allEvents {
		if event.Kind == "comment" {
			commentEventID = event.ProposalEventID
		}
	}
	if commentEventID == 0 {
		t.Fatalf("expected a comment event")
	}
	maskComment := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/redact-event", srv.handleAdminProposalEventRedact,
		eventRedactPayload(seeded.ProposalID, headAfter.Revision, commentEventID, "admin label cleanup"))
	if maskComment.Code != http.StatusOK {
		t.Fatalf("mask comment event: want 200, got %d: %s", maskComment.Code, maskComment.Body.String())
	}
	unchanged, unchangedErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if unchangedErr != nil {
		t.Fatalf("read thread after comment mask: %v", unchangedErr)
	}
	if unchanged.Revision != headAfter.Revision {
		t.Errorf("masking a non-head event must leave the head revision alone, got r%d want r%d",
			unchanged.Revision, headAfter.Revision)
	}

	// A correction at the current revision still succeeds after all this.
	fresh := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		reviseWithNotePayload(seeded.ProposalID, unchanged.Revision, "corrected bay",
			"clean replacement note", barePolygonA()))
	if fresh.Code != http.StatusOK {
		t.Fatalf("correction at the current revision: want 200, got %d: %s",
			fresh.Code, fresh.Body.String())
	}
	clean, cleanErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if cleanErr != nil {
		t.Fatalf("read thread after clean correction: %v", cleanErr)
	}
	// A clean replacement note clears the redacted flag: the live head now
	// shows fresh, unmasked content and must not keep claiming to be masked.
	if clean.NoteRedacted {
		t.Errorf("clean replacement note must clear note_redacted, got flag=true note=%q", clean.Note)
	}
	if clean.Note != "clean replacement note" {
		t.Errorf("clean replacement must persist its own fresh note through revise, got %q", clean.Note)
	}
}

// reviseWithNotePayload posts the full revise contract including a note, so
// clean-replacement semantics (finding 5) are observable through the registered
// handler rather than only through the store.
func reviseWithNotePayload(proposalID, revision int64, name, note, geometry string) string {
	return "{\"proposalId\":" + fmt.Sprintf("%d", proposalID) +
		",\"expectedRevision\":" + fmt.Sprintf("%d", revision) +
		",\"name\":\"" + name + "\",\"note\":\"" + note +
		"\",\"geometry\":" + geometry + "}"
}

// TestHeadRedactionPreservesReviseCheckpoint is the finding-5 checkpoint/gate
// half of the contract: redaction must participate in revision/conflict
// handling, and a clean replacement at the post-redaction revision must have
// coherent state. A correct conflict baseline is only useful if the thread
// stays usable through the SAME registered revise handler after the mask:
// the fresh correction must persist its own note, clear the redacted flag,
// and leave the live head showing the clean replacement rather than the
// masked tombstone. The store primitive passing this round trip while the
// registered handler refuses it (or vice versa) is exactly the contract gap
// this gate catches end-to-end.
func TestHeadRedactionPreservesReviseCheckpoint(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)

	masked := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/redact", srv.handleAdminProposalRedact,
		redactPayload(seeded.ProposalID, seeded.Revision, "visitor note contained an email address"))
	if masked.Code != http.StatusOK {
		t.Fatalf("head redaction: want 200, got %d: %s", masked.Code, masked.Body.String())
	}

	headAfter, readErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if readErr != nil {
		t.Fatalf("read thread after head redaction: %v", readErr)
	}
	if headAfter.Revision != seeded.Revision+1 {
		t.Fatalf("head redaction must advance the revision, got r%d (was r%d)",
			headAfter.Revision, seeded.Revision)
	}
	if !headAfter.NoteRedacted || headAfter.Note != "" {
		t.Fatalf("head redaction must mask the live note, got redacted=%v note=%q",
			headAfter.NoteRedacted, headAfter.Note)
	}

	stale := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, seeded.Revision, "corrected bay", barePolygonA()))
	if stale.Code != http.StatusConflict {
		t.Fatalf("correction drafted before the mask must conflict: want 409, got %d: %s",
			stale.Code, stale.Body.String())
	}

	fresh := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		reviseWithNotePayload(seeded.ProposalID, headAfter.Revision, "corrected bay",
			"clean replacement note", barePolygonA()))
	if fresh.Code != http.StatusOK {
		t.Fatalf("checkpoint after redaction: clean correction at the post-mask revision must pass through the registered handler, want 200, got %d: %s",
			fresh.Code, fresh.Body.String())
	}

	rewritten, rewriteErr := srv.admin.GetHashRegionProposal(seeded.ProposalID)
	if rewriteErr != nil {
		t.Fatalf("read thread after clean correction: %v", rewriteErr)
	}
	if rewritten.Note != "clean replacement note" {
		t.Errorf("the post-redaction checkpoint must persist the fresh note, got %q", rewritten.Note)
	}
	if rewritten.NoteRedacted {
		t.Errorf("a clean replacement through the registered handler must clear note_redacted, got flag=true")
	}
	if rewritten.Revision != headAfter.Revision+1 {
		t.Errorf("the post-redaction checkpoint must land as a new version, got revision %d (checkpoint was %d)",
			rewritten.Revision, headAfter.Revision)
	}
}

// ── PRO-1427 finding 6: decided threads and long histories stay usable. ──
// The queue window lists ONLY pending rows, so a thread an admin approved or
// rejected vanishes after reload: nobody can inspect its permanent history or
// reopen it through the real UI. History likewise renders only the first page
// with no way to ask for the next one, so a thread with more events than fit
// in a page silently loses its tail. Both reads must become bounded, filtered
// and paginated: status=all returns pending AND decided threads, and history
// exposes offset/limit/hasMore so the admin area can keep paging.

func seedDecidedAndPendingThreads(t *testing.T, srv *Server) (int64, int64, *http.Cookie, *http.Cookie) {
	t.Helper()
	if err := srv.admin.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{
		{Name: "#coast", Description: "orientation", GeometryJSON: barePolygonB()},
	}); err != nil {
		t.Fatalf("seed approved definitions: %v", err)
	}
	session, csrf := logModeratorIn(t, srv)

	approvedThread, recordErr := srv.admin.RecordHashRegionProposal(
		"#decided bay", "#coast", "will be approved", barePolygonA(), "visitor-approved")
	if recordErr != nil {
		t.Fatalf("seed approved-candidate thread: %v", recordErr)
	}
	approved := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/approve", srv.handleAdminProposalApprove,
		decisionPayload(approvedThread.ProposalID, approvedThread.Revision))
	if approved.Code != http.StatusOK {
		t.Fatalf("approve seeded thread: want 200, got %d: %s", approved.Code, approved.Body.String())
	}

	rejectedThread, rejectedErr := srv.admin.RecordHashRegionProposal(
		"#rejected cove", "", "will be rejected", barePolygonA(), "visitor-rejected")
	if rejectedErr != nil {
		t.Fatalf("seed rejected-candidate thread: %v", rejectedErr)
	}
	rejected := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reject", srv.handleAdminProposalReject,
		rejectionPayload(rejectedThread.ProposalID, rejectedThread.Revision, "duplicate boundary"))
	if rejected.Code != http.StatusOK {
		t.Fatalf("reject seeded thread: want 200, got %d: %s", rejected.Code, rejected.Body.String())
	}

	pendingThread, pendingErr := srv.admin.RecordHashRegionProposal(
		"#still pending", "", "stays in the queue", barePolygonA(), "visitor-pending")
	if pendingErr != nil {
		t.Fatalf("seed pending thread: %v", pendingErr)
	}
	return approvedThread.ProposalID, pendingThread.ProposalID, session, csrf
}

func TestDecidedThreadsStayRetrievableThroughTheQueue(t *testing.T) {
	srv := newTestAdminServer(t)
	approvedID, pendingID, session, csrf := seedDecidedAndPendingThreads(t, srv)

	pendingOnly := decodeQueuePage(t, getModeration(t, srv, session,
		"/api/admin/proposals/hash-regions", srv.handleAdminProposalQueue))
	for _, thread := range pendingOnly.Proposals {
		if thread.ProposalID == approvedID {
			t.Fatalf("default window must stay pending-only, got approved thread %d in it", approvedID)
		}
	}

	all := decodeQueuePage(t, getModeration(t, srv, session,
		"/api/admin/proposals/hash-regions?status=all", srv.handleAdminProposalQueue))
	if all.PendingCount != 1 {
		t.Errorf("pending count must stay exact under status=all, got %d", all.PendingCount)
	}
	if all.Total < 3 {
		t.Errorf("total must cover decided threads too, got %d", all.Total)
	}
	statusByID := map[int64]string{}
	for _, thread := range all.Proposals {
		statusByID[thread.ProposalID] = thread.Status
	}
	if statusByID[approvedID] != "approved" {
		t.Errorf("status=all must return the approved thread with its decided status, got %q", statusByID[approvedID])
	}
	if statusByID[pendingID] != "pending" {
		t.Errorf("status=all must still include pending threads, got %q for the pending thread", statusByID[pendingID])
	}

	rejected := decodeQueuePage(t, getModeration(t, srv, session,
		"/api/admin/proposals/hash-regions?status=rejected", srv.handleAdminProposalQueue))
	if len(rejected.Proposals) != 1 || rejected.Proposals[0].Status != "rejected" {
		t.Fatalf("status=rejected must return exactly the rejected thread(s), got %+v", rejected.Proposals)
	}

	// The decided thread stays fully operable: its history reads and a reopen
	// through the registered handler succeeds after the reload.
	history := getModeration(t, srv, session, historyPath(rejected.Proposals[0].ProposalID),
		srv.handleAdminProposalHistory)
	if history.Code != http.StatusOK {
		t.Fatalf("decided thread history: want 200, got %d: %s", history.Code, history.Body.String())
	}
	page := decodeHistoryPage(t, history)
	if !eventKindPresent(t, page, "submitted") || !eventKindPresent(t, page, "reject") {
		t.Errorf("decided-thread history must carry submission and decision events, got %+v", page.Events)
	}

	reopened := postModeration(t, srv, session, csrf,
		"/api/admin/proposals/hash-regions/reopen", srv.handleAdminProposalReopen,
		decisionPayload(rejected.Proposals[0].ProposalID, rejected.Proposals[0].Revision))
	if reopened.Code != http.StatusOK {
		t.Fatalf("reopened decided thread via queue retrieval: want 200, got %d: %s", reopened.Code, reopened.Body.String())
	}
}

func TestDecidedThreadQueueWindowIsBoundedAndPaginated(t *testing.T) {
	srv := newTestAdminServer(t)
	_, _, session, _ := seedDecidedAndPendingThreads(t, srv)

	first := decodeQueuePage(t, getModeration(t, srv, session,
		"/api/admin/proposals/hash-regions?status=all&limit=1&offset=0", srv.handleAdminProposalQueue))
	if len(first.Proposals) != 1 {
		t.Fatalf("limit=1 must return exactly one thread, got %d", len(first.Proposals))
	}
	if first.Limit != 1 || first.Offset != 0 {
		t.Errorf("page echo must report the bounded window, got limit=%d offset=%d", first.Limit, first.Offset)
	}

	second := decodeQueuePage(t, getModeration(t, srv, session,
		"/api/admin/proposals/hash-regions?status=all&limit=1&offset=1", srv.handleAdminProposalQueue))
	if len(second.Proposals) != 1 {
		t.Fatalf("offset=1 must yield the next thread, got %d", len(second.Proposals))
	}
	if second.Proposals[0].ProposalID == first.Proposals[0].ProposalID {
		t.Errorf("windows must not repeat a thread: both pages returned %d", second.Proposals[0].ProposalID)
	}

	last := decodeQueuePage(t, getModeration(t, srv, session,
		"/api/admin/proposals/hash-regions?status=all&limit=1&offset="+fmt.Sprintf("%d", first.Total), srv.handleAdminProposalQueue))
	if len(last.Proposals) != 0 {
		t.Errorf("offset past total must return an empty window, got %+v", last.Proposals)
	}
}

func TestHistoryBeyondFirstPageStaysReadableThroughContinuation(t *testing.T) {
	srv := newTestAdminServer(t)
	if err := srv.admin.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{
		{Name: "#coast", Description: "orientation", GeometryJSON: barePolygonB()},
	}); err != nil {
		t.Fatalf("seed approved definitions: %v", err)
	}
	session, _ := logModeratorIn(t, srv)

	// One thread, 105 events: submitted + 104 attributed comments. The store's
	// page cap is 200 and the handler default is 100, so this thread's tail
	// already exceeds a whole default page.
	thread, recordErr := srv.admin.RecordHashRegionProposal(
		"#chatty bay", "#coast", "long discussion", barePolygonA(), "visitor-chatty")
	if recordErr != nil {
		t.Fatalf("seed chatty thread: %v", recordErr)
	}
	const commentCount = 104
	for i := 0; i < commentCount; i++ {
		comment := fmt.Sprintf("follow-up %d", i+1)
		if addErr := srv.admin.AddHashRegionProposalComment(
			thread.ProposalID, thread.Revision, comment, 1, "mod"); addErr != nil {
			t.Fatalf("seed comment %d: %v", i+1, addErr)
		}
	}

	first := decodeHistoryPage(t, getModeration(t, srv, session, historyPath(thread.ProposalID),
		srv.handleAdminProposalHistory))
	if first.Total != int64(commentCount)+1 {
		t.Fatalf("history total must count every permanent event, got %d want %d", first.Total, commentCount+1)
	}
	if len(first.Events) != 100 {
		t.Fatalf("default page must render exactly the bounded default window, got %d events", len(first.Events))
	}
	if first.Offset != 0 || first.Limit != 100 {
		t.Errorf("history page must echo offset/limit, got offset=%d limit=%d", first.Offset, first.Limit)
	}
	if first.HasMore == nil || !*first.HasMore {
		t.Errorf("a page that stops short of total must report hasMore=true, got %v", first.HasMore)
	}

	next := decodeHistoryPage(t, getModeration(t, srv, session,
		historyPath(thread.ProposalID)+"?limit=100&offset=100", srv.handleAdminProposalHistory))
	if len(next.Events) != commentCount+1-100 {
		t.Fatalf("continuation page must return the remaining tail events, got %d want %d",
			len(next.Events), commentCount+1-100)
	}
	if next.Offset != 100 {
		t.Errorf("continuation must echo offset=100, got %d", next.Offset)
	}
	if next.HasMore == nil || *next.HasMore {
		t.Errorf("the final continuation page must report hasMore=false, got %v", next.HasMore)
	}

	// The tail is REAL content: the last seeded comment appears exactly once,
	// across both pages, with no overlap between windows.
	seen := map[int64]bool{}
	for _, event := range append(append([]historyEventView{}, first.Events...), next.Events...) {
		if seen[event.ProposalEventID] {
			t.Fatalf("event %d appeared on two history pages", event.ProposalEventID)
		}
		seen[event.ProposalEventID] = true
	}
	lastComment := fmt.Sprintf("follow-up %d", commentCount)
	foundTail := false
	for _, event := range next.Events {
		if event.Note == lastComment && event.Kind == "comment" && event.ActorLabel == "mod" {
			foundTail = true
		}
	}
	if !foundTail {
		t.Errorf("continuation page must carry the newest attributed comment %q, got %+v", lastComment, next.Events)
	}
}
