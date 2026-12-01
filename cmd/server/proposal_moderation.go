package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/meshcore-analyzer/admindb"
)

// Authenticated hash-region proposal moderation (PRO-1427 slice 3).
//
// The pending queue, one thread's permanent history, and every decision live
// behind requireAdmin, and every state-changing route behind requireCSRF too
// (see the registrations in routes.go): a visitor holding a pending thread can
// neither read nor mutate this record, and a bare session cookie cannot write
// one. The Store primitives in internal/admindb.go are the whole decision —
// approve-once (decision + event + hash_regions insert in ONE transaction),
// rejection with the required administrator-written reason, reopen at the SAME
// revision, corrections as new versions, comments pinned to the candidate
// version they discuss, and the two narrow redaction tombstones. This layer
// only maps those refusals onto HTTP: a stale revision, a thread that already
// carries a decision, or a parent an intervening admin change removed is 409 so
// a second administrator's work is never silently discarded, and a thread that
// is not there is 404.
//
// Proposal history (visitor notes, admin discussion, rejection reasons,
// redaction reasons) is admin-only: nothing here is reachable without a
// logged-in admin, and nothing here touches the packet DB — admin.db is the
// only writable DB and cmd/server keeps its read-only connection.
//
// Corrections replace the whole candidate (name/parent/note/geometry), the same
// full-replace shape the hash-region editor already uses, so the admin area
// resends the complete candidate it is holding rather than implying a diff.

const (
	// maxModerationRequestBytes mirrors the existing 1 MiB admin PUT cap.
	maxModerationRequestBytes = 1 << 20
	// adminProposalQueuePath is the pending-review queue route; one thread's
	// history hangs off the same prefix as /{id}. Page sizes stay inside the
	// store's display caps (admindb.proposalMaxQueuePage /
	// admindb.proposalMaxEventsPage) so a queue page cannot ask to render an
	// unbounded record.
	proposalAdminQueuePath   = "/api/admin/proposals/hash-regions"
	proposalQueueDefaultPage = 50
	proposalHistoryDefault   = 100
)

// moderationRequest is one moderation call's body: the thread id plus the
// revision the caller read. Every write carries that expected revision, which
// is what turns a concurrent edit into a conflict instead of lost work.
type moderationRequest struct {
	ProposalID       int64           `json:"proposalId"`
	ExpectedRevision int64           `json:"expectedRevision"`
	ProposalEventID  int64           `json:"eventId"`
	Reason           string          `json:"reason"`
	Comment          string          `json:"comment"`
	ProposalName     string          `json:"name"`
	ParentName       string          `json:"parentName"`
	Note             string          `json:"note"`
	Geometry         json.RawMessage `json:"geometry"`
}

type adminProposalQueuePage struct {
	PendingCount int64                       `json:"pendingCount"`
	Total        int64                       `json:"total"`
	Status       string                      `json:"status"`
	Offset       int64                       `json:"offset"`
	Limit        int64                       `json:"limit"`
	HasMore      bool                        `json:"hasMore"`
	Proposals    []adminProposalThreadView   `json:"proposals"`
	Approved     []adminProposalBoundaryView `json:"approved"`
	// SaveRevision is the current hash_regions publish token (finding 9).
	// The one-page review UI shares its editor snapshot with this queue
	// poll, so after any publish — typically an approval — the page can
	// refresh its optimistic-concurrency token from the response it already
	// receives instead of silently holding a stale snapshot that would
	// conflict (or worse, blind-replace) on the next ordinary save.
	SaveRevision int64 `json:"saveRevision"`
}

// adminProposalThreadView is one queued candidate as the store holds it: the
// submitted name/parent/note/geometry unchanged, plus where the thread sits
// (status + revision) and when it arrived.
type adminProposalThreadView struct {
	ProposalID   int64  `json:"proposalId"`
	ProposalName string `json:"proposalName"`
	ParentName   string `json:"parentName"`
	Note         string `json:"note"`
	NoteRedacted bool   `json:"noteRedacted"`
	GeometryJSON string `json:"geometryJson"`
	Status       string `json:"status"`
	Revision     int64  `json:"revision"`
	SubmittedAt  string `json:"submittedAt"`
	UpdatedAt    string `json:"updatedAt"`
}

// adminProposalBoundaryView is an already-published hash region shown
// alongside the pending candidate so review can compare the proposed shape
// against the boundaries that already exist.
type adminProposalBoundaryView struct {
	Name         string `json:"name"`
	ParentName   string `json:"parentName"`
	GeometryJSON string `json:"geometryJson"`
}

type adminProposalHistoryPage struct {
	ProposalID int64                    `json:"proposalId"`
	Total      int64                    `json:"total"`
	Offset     int64                    `json:"offset"`
	Limit      int64                    `json:"limit"`
	HasMore    bool                     `json:"hasMore"`
	Events     []adminProposalEventView `json:"events"`
}

// adminProposalEventView is one permanent history row: who did what (actor),
// which candidate version it applied to (revision) and what that version held
// (snapshot), plus the redaction tombstone's target. Masked rows keep their
// identity and lose only the masked free text.
type adminProposalEventView struct {
	ProposalEventID      int64  `json:"eventId"`
	ProposalID           int64  `json:"proposalId"`
	Revision             int64  `json:"revision"`
	Kind                 string `json:"kind"`
	ActorType            string `json:"actorType"`
	ActorLabel           string `json:"actorLabel"`
	Note                 string `json:"note"`
	Redacted             bool   `json:"redacted"`
	RedactionTargetID    int64  `json:"redactionTargetId"`
	SnapshotName         string `json:"snapshotName"`
	SnapshotParentName   string `json:"snapshotParentName"`
	SnapshotGeometryJSON string `json:"snapshotGeometryJson"`
	OccurredAt           string `json:"occurredAt"`
}

// adminProposalModerationResult reports the thread as the store settled it, so
// the caller can re-read from the current revision instead of assuming.
type adminProposalModerationResult struct {
	ProposalID   int64  `json:"proposalId"`
	ProposalName string `json:"proposalName"`
	ParentName   string `json:"parentName"`
	Revision     int64  `json:"revision"`
	Status       string `json:"status"`
}

// adminProposalEventRedactionResult reports a masked history row by identity:
// the row stays in the record, its free text no longer does, and the appended
// redaction event names what was masked.
type adminProposalEventRedactionResult struct {
	ProposalEventID int64  `json:"eventId"`
	Redacted        bool   `json:"redacted"`
	Confirmation    string `json:"confirmation"`
}

// proposalMaskedConfirmation reports a redaction: the masked row keeps its
// identity and the appended tombstone event keeps the reason, so the record
// still says something was removed without still carrying it.
const proposalMaskedConfirmation = "Recorded row masked; the redaction event keeps its reason."

// proposalTimeText renders a stored timestamp for display. A corrupt or absent
// value reads back as the zero time, which is reported as blank rather than a
// bogus 1899 date.
func proposalTimeText(moment time.Time) string {
	if moment.UTC().Year() < 1970 {
		return ""
	}
	return moment.Format(time.RFC3339)
}

// The store clamps page windows and free-text lengths itself (admindb.go's
// proposal caps); repeating the limits here keeps the HTTP boundary explicit
// about what a page may ask to render.
const (
	proposalQueueMaxPage    = 200
	proposalHistoryMaxPage  = 200
	proposalCommentMaxRunes = 2000
	proposalReasonMaxRunes  = 2000
)

func proposalThreadView(thread admindb.HashRegionProposal) adminProposalThreadView {
	return adminProposalThreadView{
		ProposalID:   thread.ProposalID,
		ProposalName: thread.ProposalName,
		ParentName:   thread.ParentName,
		Note:         thread.Note,
		NoteRedacted: thread.NoteRedacted,
		GeometryJSON: thread.GeometryJSON,
		Status:       thread.Status,
		Revision:     thread.Revision,
		SubmittedAt:  proposalTimeText(thread.SubmittedAt),
		UpdatedAt:    proposalTimeText(thread.UpdatedAt),
	}
}

func moderationResultView(settled admindb.HashRegionProposal) adminProposalModerationResult {
	return adminProposalModerationResult{
		ProposalID:   settled.ProposalID,
		ProposalName: settled.ProposalName,
		ParentName:   settled.ParentName,
		Revision:     settled.Revision,
		Status:       settled.Status,
	}
}

func moderationBoundaryView(definition admindb.HashRegionDefinition) adminProposalBoundaryView {
	return adminProposalBoundaryView{
		Name:         definition.Name,
		ParentName:   definition.ParentName,
		GeometryJSON: definition.GeometryJSON,
	}
}

func moderationEventView(event admindb.ProposalEvent) adminProposalEventView {
	return adminProposalEventView{
		ProposalEventID:      event.ProposalEventID,
		ProposalID:           event.ProposalID,
		Revision:             event.Revision,
		Kind:                 event.Kind,
		ActorType:            event.ActorType,
		ActorLabel:           event.ActorLabel,
		Note:                 event.Note,
		Redacted:             event.Redacted,
		RedactionTargetID:    event.RedactionTargetID,
		SnapshotName:         event.SnapshotName,
		SnapshotParentName:   event.SnapshotParentName,
		SnapshotGeometryJSON: event.SnapshotGeometryJSON,
		OccurredAt:           proposalTimeText(event.OccurredAt),
	}
}

func moderationActor(r *http.Request, w http.ResponseWriter) (*admindb.Admin, bool) {
	signedIn := adminFromContext(r.Context())
	if signedIn == nil {
		writeError(w, http.StatusUnauthorized, "not logged in")
		return nil, false
	}
	return signedIn, true
}

func moderationThreadPathID(path string) (int64, error) {
	segments := strings.Split(strings.TrimRight(path, "/"), "/")
	tail := segments[len(segments)-1]
	if tail == "" {
		return 0, errors.New("proposal thread id missing")
	}
	id, parseErr := strconv.ParseInt(tail, 10, 64)
	if parseErr != nil {
		return 0, errors.New("proposal thread id must be numeric")
	}
	return id, nil
}

// moderationRequestBody reads one moderation call inside the existing 1 MiB
// admin PUT cap and insists on exactly one JSON value, so a trailing second
// record cannot smuggle a second decision onto one request.
func moderationRequestBody(w http.ResponseWriter, r *http.Request) (moderationRequest, bool) {
	r.Body = http.MaxBytesReader(w, r.Body, maxModerationRequestBytes)
	var body moderationRequest
	decoder := json.NewDecoder(r.Body)
	if err := decoder.Decode(&body); err != nil {
		if _, overflow := err.(*http.MaxBytesError); overflow {
			writeError(w, http.StatusRequestEntityTooLarge, "request body exceeds 1 MiB limit")
			return body, false
		}
		writeError(w, http.StatusBadRequest, "invalid JSON body")
		return body, false
	}
	if err := decoder.Decode(&struct{}{}); err != io.EOF {
		writeError(w, http.StatusBadRequest, "request body must contain exactly one JSON value")
		return body, false
	}
	return body, true
}

// proposalStoreFailure maps a Store refusal onto HTTP without touching the
// thread: an absent thread is 404, and a stale revision, an already-decided
// thread, a taken name, a parent an intervening admin change removed, or an
// already-masked redaction target is 409, so a competing administrator's work
// surfaces as a conflict they can re-read and re-apply rather than being
// silently discarded. The required rejection reason is a 400 the caller can
// fix in place; pending capacity is a 413.
func proposalStoreFailure(w http.ResponseWriter, err error) {
	if errors.Is(err, admindb.ErrProposalReasonRequired) {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	// A canonical name the ordinary editor would refuse (over the 64-character
	// rule) is caller input, not a server fault: surface the same refusal.
	if strings.Contains(err.Error(), "exceeds") && strings.Contains(err.Error(), "characters") {
		writeError(w, http.StatusBadRequest, err.Error())
		return
	}
	if errors.Is(err, admindb.ErrProposalLimitReached) || errors.Is(err, admindb.ErrProposalApprovedLimitReached) {
		writeError(w, http.StatusRequestEntityTooLarge, err.Error())
		return
	}
	conflict := errors.Is(err, admindb.ErrProposalStaleRevision)
	conflict = conflict || errors.Is(err, admindb.ErrProposalAlreadyDecided)
	conflict = conflict || errors.Is(err, admindb.ErrProposalNameTaken)
	conflict = conflict || errors.Is(err, admindb.ErrProposalParentUnapproved)
	conflict = conflict || errors.Is(err, admindb.ErrProposalRedactionTargetMissing)
	if conflict {
		writeError(w, http.StatusConflict, err.Error())
		return
	}
	if errors.Is(err, admindb.ErrProposalMissing) {
		writeError(w, http.StatusNotFound, err.Error())
		return
	}
	log.Printf("[proposals] moderation refused: %v", err)
	writeError(w, http.StatusInternalServerError, "proposal moderation failed")
}

// handleAdminProposalQueue is the private review queue: pending threads
// oldest-first with the candidate exactly as submitted, plus the already
// approved boundaries for orientation. The store clamps the page window;
// the offset is clamped here so a hand-typed negative cannot skip past the
// queue head.
func (s *Server) handleAdminProposalQueue(w http.ResponseWriter, r *http.Request) {
	_, signedIn := moderationActor(r, w)
	if !signedIn {
		return
	}
	limit := int64(queryLimit(r, proposalQueueDefaultPage, proposalQueueMaxPage))
	offset := int64(queryInt(r, "offset", 0))
	if offset < 0 {
		offset = 0
	}
	// status= keeps the default review window pending-only while giving the
	// admin area a bounded way back to decided threads (finding 6): "all"
	// returns every thread, "approved"/"rejected" one decided class each. A
	// present-but-blank status= is treated like the default, not like "all".
	filter := strings.TrimSpace(r.URL.Query().Get("status"))
	if filter == "" {
		filter = "pending"
	}
	switch filter {
	case "pending", "approved", "rejected", "all":
	default:
		writeError(w, http.StatusBadRequest, "proposal thread filter must be pending, approved, rejected or all")
		return
	}
	queued, queueErr := s.admin.ListHashRegionProposals(filter, limit, offset)
	if queueErr != nil {
		proposalStoreFailure(w, queueErr)
		return
	}
	pendingCount, countErr := s.admin.CountPendingHashRegionProposals()
	if countErr != nil {
		proposalStoreFailure(w, countErr)
		return
	}
	total, totalErr := s.admin.CountHashRegionProposalsFiltered(filter)
	if totalErr != nil {
		proposalStoreFailure(w, totalErr)
		return
	}
	boundaries, boundaryErr := s.admin.ListHashRegionDefinitions()
	if boundaryErr != nil {
		proposalStoreFailure(w, boundaryErr)
		return
	}
	threads := make([]adminProposalThreadView, 0, len(queued))
	for _, thread := range queued {
		threads = append(threads, proposalThreadView(thread))
	}
	approved := make([]adminProposalBoundaryView, 0, len(boundaries))
	for _, boundary := range boundaries {
		approved = append(approved, moderationBoundaryView(boundary))
	}
	saveRevision, revisionErr := s.admin.GetHashRegionsSaveRevision()
	if revisionErr != nil {
		proposalStoreFailure(w, revisionErr)
		return
	}
	writeJSON(w, adminProposalQueuePage{
		PendingCount: pendingCount,
		Total:        total,
		Status:       filter,
		Offset:       offset,
		Limit:        limit,
		HasMore:      offset+int64(len(threads)) < total,
		Proposals:    threads,
		Approved:     approved,
		SaveRevision: saveRevision,
	})
}

// handleAdminProposalHistory renders one thread's permanent record: the
// submission, every correction, every attributed comment, every decision and
// every redaction tombstone, oldest-first. Masked rows keep their identity and
// lose only the masked free text. This read is admin-only: a visitor cannot
// see proposal history at all. The thread id is taken from the URL path tail
// rather than a mux path parameter, so the handler behaves the same whether
// mux routed it or a caller invoked it directly.
func (s *Server) handleAdminProposalHistory(w http.ResponseWriter, r *http.Request) {
	_, signedIn := moderationActor(r, w)
	if !signedIn {
		return
	}
	proposalID, idErr := moderationThreadPathID(r.URL.Path)
	if idErr != nil {
		writeError(w, http.StatusBadRequest, idErr.Error())
		return
	}
	_, threadErr := s.admin.GetHashRegionProposal(proposalID)
	if threadErr != nil {
		proposalStoreFailure(w, threadErr)
		return
	}
	limit := int64(queryLimit(r, proposalHistoryDefault, proposalHistoryMaxPage))
	offset := int64(queryInt(r, "offset", 0))
	if offset < 0 {
		offset = 0
	}
	events, eventErr := s.admin.ListHashRegionProposalEvents(proposalID, limit, offset)
	if eventErr != nil {
		proposalStoreFailure(w, eventErr)
		return
	}
	total, totalErr := s.admin.CountHashRegionProposalEvents(proposalID)
	if totalErr != nil {
		proposalStoreFailure(w, totalErr)
		return
	}
	rows := make([]adminProposalEventView, 0, len(events))
	for _, event := range events {
		rows = append(rows, moderationEventView(event))
	}
	writeJSON(w, adminProposalHistoryPage{
		ProposalID: proposalID,
		Total:      total,
		Offset:     offset,
		Limit:      limit,
		HasMore:    offset+int64(len(rows)) < total,
		Events:     rows,
	})
}

// moderationFreeText is the admin-side free-text rule applied BEFORE the
// store: a blank comment or a blank redaction reason is a 400 the caller can
// fix, not a store fault dressed up as a 500.
func moderationFreeText(value string, maxRunes int, label string, w http.ResponseWriter) bool {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		writeError(w, http.StatusBadRequest, label+" cannot be blank")
		return false
	}
	if utf8.RuneCountInString(trimmed) > maxRunes {
		writeError(w, http.StatusBadRequest,
			fmt.Sprintf("%s exceeds %d characters", label, maxRunes),
		)
		return false
	}
	return true
}

// moderationDecisionRequest resolves both gates a mutating moderation call
// needs: the logged-in admin the appended event is attributed to, and the
// bounded JSON body. A nil admin means a gate already answered the request.
func moderationDecisionRequest(w http.ResponseWriter, r *http.Request) (moderationRequest, *admindb.Admin) {
	moderator, signedIn := moderationActor(r, w)
	if !signedIn {
		return moderationRequest{}, moderator
	}
	body, decoded := moderationRequestBody(w, r)
	if !decoded {
		return moderationRequest{}, moderator
	}
	return body, moderator
}

// handleAdminProposalApprove publishes a pending thread exactly once: the
// Store primitive re-checks the then-current approved set and parent, inserts
// the reviewed definition into hash_regions, appends the approval event and
// moves the thread out of pending in ONE transaction. A replay, a thread that
// already carries a decision, or a parent an intervening admin change removed
// is a conflict that leaves the thread untouched.
func (s *Server) handleAdminProposalApprove(w http.ResponseWriter, r *http.Request) {
	body, moderator := moderationDecisionRequest(w, r)
	if moderator == nil {
		return
	}
	settled, err := s.admin.ApproveHashRegionProposal(
		body.ProposalID, body.ExpectedRevision, moderator.ID, moderator.Username,
	)
	if err != nil {
		proposalStoreFailure(w, err)
		return
	}
	writeJSON(w, moderationResultView(settled))
}

// handleAdminProposalReject settles a thread as rejected. The reason is
// mandatory: the store refuses a blank one (ErrProposalReasonRequired, mapped
// to 400) because a rejection with no recorded why leaves the permanent
// admin-only history unusable. Visitors never receive it in v1.
func (s *Server) handleAdminProposalReject(w http.ResponseWriter, r *http.Request) {
	body, moderator := moderationDecisionRequest(w, r)
	if moderator == nil {
		return
	}
	settled, err := s.admin.RejectHashRegionProposal(
		body.ProposalID, body.ExpectedRevision, body.Reason,
		moderator.ID, moderator.Username,
	)
	if err != nil {
		proposalStoreFailure(w, err)
		return
	}
	writeJSON(w, moderationResultView(settled))
}

// handleAdminProposalReopen returns a rejected thread to pending at the SAME
// revision: the rejection and its reason stay in the permanent history, and
// the candidate returns exactly as it was when it was turned down.
func (s *Server) handleAdminProposalReopen(w http.ResponseWriter, r *http.Request) {
	body, moderator := moderationDecisionRequest(w, r)
	if moderator == nil {
		return
	}
	settled, err := s.admin.ReopenHashRegionProposal(
		body.ProposalID, body.ExpectedRevision, moderator.ID, moderator.Username,
	)
	if err != nil {
		proposalStoreFailure(w, err)
		return
	}
	writeJSON(w, moderationResultView(settled))
}

// handleAdminProposalComment appends an admin-only discussion row pinned to
// the candidate version the caller read, so a remark written against one
// shape cannot be posted onto another administrator's correction.
func (s *Server) handleAdminProposalComment(w http.ResponseWriter, r *http.Request) {
	body, moderator := moderationDecisionRequest(w, r)
	if moderator == nil {
		return
	}
	if !moderationFreeText(body.Comment, proposalCommentMaxRunes, "proposal comment", w) {
		return
	}
	err := s.admin.AddHashRegionProposalComment(
		body.ProposalID, body.ExpectedRevision, body.Comment,
		moderator.ID, moderator.Username,
	)
	if err != nil {
		proposalStoreFailure(w, err)
		return
	}
	settled, readErr := s.admin.GetHashRegionProposal(body.ProposalID)
	if readErr != nil {
		_ = settled
		proposalStoreFailure(w, readErr)
		return
	}
	writeJSON(w, moderationResultView(settled))
}

// handleAdminProposalRevise is an administrator correction: it writes a NEW
// version of the candidate and keeps the superseded one in the event stream.
// The whole candidate (name, parent, note, geometry) is replaced, the same
// full-replace shape the hash-region editor already uses, so review resends
// the complete candidate it is holding rather than implying a diff. Geometry
// goes through the SAME canonical validator the public submission path uses,
// so a correction can never store a shape the parser would reject; a refused
// correction leaves the head untouched.
func (s *Server) handleAdminProposalRevise(w http.ResponseWriter, r *http.Request) {
	body, moderator := moderationDecisionRequest(w, r)
	if moderator == nil {
		return
	}
	proposalName := strings.TrimSpace(body.ProposalName)
	if proposalName == "" {
		writeError(w, http.StatusBadRequest, "hash region name is required")
		return
	}
	geometryJSON, geometryErr := validatePublicProposalGeometry(body.Geometry)
	if geometryErr != nil {
		_ = geometryJSON
		writeError(w, http.StatusBadRequest, geometryErr.Error())
		return
	}
	settled, err := s.admin.ReviseHashRegionProposal(
		body.ProposalID, body.ExpectedRevision, proposalName,
		body.ParentName, body.Note, geometryJSON,
		moderator.ID, moderator.Username,
	)
	if err != nil {
		proposalStoreFailure(w, err)
		return
	}
	writeJSON(w, moderationResultView(settled))
}

// handleAdminProposalRedact masks the live head note of a thread. The thread,
// its revision counter and every event survive; only the head note text is
// blanked, noteRedacted flags that it was, and the appended redaction event
// records why. Re-masking an already masked note conflicts.
func (s *Server) handleAdminProposalRedact(w http.ResponseWriter, r *http.Request) {
	body, moderator := moderationDecisionRequest(w, r)
	if moderator == nil {
		return
	}
	if !moderationFreeText(body.Reason, proposalReasonMaxRunes, "redaction reason", w) {
		return
	}
	err := s.admin.RedactHashRegionProposalNote(
		body.ProposalID, body.ExpectedRevision, body.Reason,
		moderator.ID, moderator.Username,
	)
	if err != nil {
		proposalStoreFailure(w, err)
		return
	}
	settled, readErr := s.admin.GetHashRegionProposal(body.ProposalID)
	if readErr != nil {
		proposalStoreFailure(w, readErr)
		return
	}
	writeJSON(w, moderationResultView(settled))
}

// handleAdminProposalEventRedact masks one named history row: the row keeps
// its identity (id, kind, actor, revision, timestamp, redaction flag and its
// candidate snapshot) and loses only the masked free text, and a redaction
// event naming the masked row is appended, so the record still says something
// was removed without still carrying it. Masking an already masked row is a
// conflict, never a second silent update.
func (s *Server) handleAdminProposalEventRedact(w http.ResponseWriter, r *http.Request) {
	body, moderator := moderationDecisionRequest(w, r)
	if moderator == nil {
		return
	}
	if body.ProposalEventID <= 0 {
		writeError(w, http.StatusBadRequest, "eventId must name the recorded row to mask")
		return
	}
	if body.ProposalID <= 0 || body.ExpectedRevision <= 0 {
		writeError(w, http.StatusBadRequest, "proposalId and expectedRevision are required")
		return
	}
	if !moderationFreeText(body.Reason, proposalReasonMaxRunes, "redaction reason", w) {
		return
	}
	err := s.admin.RedactHashRegionProposalEventScoped(
		body.ProposalID, body.ExpectedRevision, body.ProposalEventID, body.Reason, moderator.ID, moderator.Username,
	)
	if err != nil {
		proposalStoreFailure(w, err)
		return
	}
	writeJSON(w, adminProposalEventRedactionResult{
		ProposalEventID: body.ProposalEventID,
		Redacted:        true,
		Confirmation:    proposalMaskedConfirmation,
	})
}
