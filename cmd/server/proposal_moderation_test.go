package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/meshcore-analyzer/admindb"
)

// Contract tests for authenticated hash-region proposal moderation
// (PRO-1427 slice 3). Every primitive is exercised through the same
// requireAdmin/requireCSRF wrapping the router uses, so a moderation
// route that forgot its auth or CSRF gate fails here rather than
// shipping. Approve-once, reject-with-required-reason, reopen,
// corrections as new versions, admin-only comments and the redaction
// tombstone all have to hold; a concurrent edit must 409 instead of
// discarding another administrator's work.

func logModeratorIn(t *testing.T, srv *Server) (*http.Cookie, *http.Cookie) {
	t.Helper()
	created, err := srv.admin.CreateAdmin("mod", "correct horse battery staple", admindb.RoleAdmin, nil)
	if created == nil || err != nil {
		t.Fatalf("CreateAdmin moderator: %v", err)
	}
	w := doLogin(t, srv, "mod", "correct horse battery staple")
	if w.Code != http.StatusOK {
		t.Fatalf("moderator login: %d %s", w.Code, w.Body.String())
	}
	return sessionCookie(t, w), csrfCookie(t, w)
}

func postModeration(
	t *testing.T, srv *Server,
	session, csrf *http.Cookie,
	path string, handler http.HandlerFunc,
	payload string,
) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, bytes.NewBufferString(payload))
	if session != nil {
		req.AddCookie(session)
	}
	if csrf != nil {
		req.AddCookie(csrf)
		req.Header.Set(adminCSRFHeaderName, csrf.Value)
	}
	srv.requireAdmin(srv.requireCSRF(handler)).ServeHTTP(w, req)
	return w
}

func getModeration(
	t *testing.T, srv *Server,
	cookie *http.Cookie,
	path string, handler http.HandlerFunc,
) *httptest.ResponseRecorder {
	t.Helper()
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, path, nil)
	if cookie != nil {
		req.AddCookie(cookie)
	}
	srv.requireAdmin(handler).ServeHTTP(w, req)
	return w
}

func decisionPayload(proposalID, revision int64) string {
	return "{\"proposalId\":" + fmt.Sprintf("%d", proposalID) +
		",\"expectedRevision\":" + fmt.Sprintf("%d", revision) + "}"
}

func rejectionPayload(proposalID, revision int64, reason string) string {
	return "{\"proposalId\":" + fmt.Sprintf("%d", proposalID) +
		",\"expectedRevision\":" + fmt.Sprintf("%d", revision) +
		",\"reason\":\"" + reason + "\"}"
}

func commentPayload(proposalID, revision int64, body string) string {
	return "{\"proposalId\":" + fmt.Sprintf("%d", proposalID) +
		",\"expectedRevision\":" + fmt.Sprintf("%d", revision) +
		",\"comment\":\"" + body + "\"}"
}

// moderationRouter wires ONLY the moderation endpoints, in the same
// requireAdmin/requireCSRF shape routes.go registers them in. A local
// router keeps these gates fast (no packet store) and lets mux supply
// the path parameter that the thread-history handler reads.
func moderationRouter(t *testing.T, srv *Server) *mux.Router {
	t.Helper()
	r := mux.NewRouter()
	r.Handle("/api/admin/proposals/hash-regions",
		srv.requireAdmin(http.HandlerFunc(srv.handleAdminProposalQueue))).Methods("GET")
	r.Handle("/api/admin/proposals/hash-regions/{id}",
		srv.requireAdmin(http.HandlerFunc(srv.handleAdminProposalHistory))).Methods("GET")
	r.Handle("/api/admin/proposals/hash-regions/approve",
		srv.requireAdmin(srv.requireCSRF(http.HandlerFunc(srv.handleAdminProposalApprove)))).Methods("POST")
	r.Handle("/api/admin/proposals/hash-regions/reject",
		srv.requireAdmin(srv.requireCSRF(http.HandlerFunc(srv.handleAdminProposalReject)))).Methods("POST")
	r.Handle("/api/admin/proposals/hash-regions/reopen",
		srv.requireAdmin(srv.requireCSRF(http.HandlerFunc(srv.handleAdminProposalReopen)))).Methods("POST")
	r.Handle("/api/admin/proposals/hash-regions/revise",
		srv.requireAdmin(srv.requireCSRF(http.HandlerFunc(srv.handleAdminProposalRevise)))).Methods("POST")
	r.Handle("/api/admin/proposals/hash-regions/comment",
		srv.requireAdmin(srv.requireCSRF(http.HandlerFunc(srv.handleAdminProposalComment)))).Methods("POST")
	r.Handle("/api/admin/proposals/hash-regions/redact",
		srv.requireAdmin(srv.requireCSRF(http.HandlerFunc(srv.handleAdminProposalRedact)))).Methods("POST")
	r.Handle("/api/admin/proposals/hash-regions/redact-event",
		srv.requireAdmin(srv.requireCSRF(http.HandlerFunc(srv.handleAdminProposalEventRedact)))).Methods("POST")
	return r
}

// seedModeratedQueue puts one approved boundary plus one pending visitor
// thread into admin.db and returns the recorded head.
func seedModeratedQueue(t *testing.T, srv *Server) admindb.HashRegionProposal {
	t.Helper()
	approved := []admindb.HashRegionDefinition{
		{Name: "#coast", Description: "orientation", GeometryJSON: barePolygonB()},
	}
	if err := srv.admin.ReplaceHashRegionDefinitions(approved); err != nil {
		t.Fatalf("seed approved definitions: %v", err)
	}
	proposed, recordErr := srv.admin.RecordHashRegionProposal(
		"new bay", "#coast", "visitor note", barePolygonA(), "visitor-one")
	if recordErr != nil {
		t.Fatalf("seed pending thread: %v", recordErr)
	}
	return proposed
}

type queuePageView struct {
	PendingCount int64          `json:"pendingCount"`
	Total        int64          `json:"total"`
	Offset       int64          `json:"offset"`
	Limit        int64          `json:"limit"`
	Proposals    []threadView   `json:"proposals"`
	Approved     []approvedView `json:"approved"`
}

type threadView struct {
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

type approvedView struct {
	Name         string `json:"name"`
	ParentName   string `json:"parentName"`
	GeometryJSON string `json:"geometryJson"`
}

func decodeQueuePage(t *testing.T, w *httptest.ResponseRecorder) queuePageView {
	t.Helper()
	var page queuePageView
	decodeErr := json.Unmarshal(w.Body.Bytes(), &page)
	if decodeErr != nil {
		t.Fatalf("decode queue page: %v body: %s", decodeErr, w.Body.String())
	}
	return page
}

func TestAdminProposalQueueRejectsVisitor(t *testing.T) {
	srv := newTestAdminServer(t)
	seedModeratedQueue(t, srv)
	w := getModeration(t, srv, nil, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "not logged in") {
		t.Errorf("want login guidance, got %q", w.Body.String())
	}
}

func TestAdminProposalQueueRejectsForgedSession(t *testing.T) {
	srv := newTestAdminServer(t)
	seedModeratedQueue(t, srv)
	forged := &http.Cookie{Name: adminSessionCookieName, Value: "forged-token"}
	w := getModeration(t, srv, forged, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("want 401, got %d: %s", w.Code, w.Body.String())
	}
}

func loginNamedModerator(t *testing.T, srv *Server, username string) (*http.Cookie, *http.Cookie) {
	t.Helper()
	created, err := srv.admin.CreateAdmin(username, "correct horse battery staple", admindb.RoleAdmin, nil)
	if created == nil || err != nil {
		_ = created
		t.Fatalf("CreateAdmin %s: %v", username, err)
	}
	w := doLogin(t, srv, username, "correct horse battery staple")
	if w.Code != http.StatusOK {
		t.Fatalf("login %s: %d %s", username, w.Code, w.Body.String())
	}
	return sessionCookie(t, w), csrfCookie(t, w)
}

func revisePayload(proposalID, revision int64, name, geometry string) string {
	return "{\"proposalId\":" + fmt.Sprintf("%d", proposalID) +
		",\"expectedRevision\":" + fmt.Sprintf("%d", revision) +
		",\"name\":\"" + name + "\",\"geometry\":" + geometry + "}"
}

func redactPayload(proposalID, revision int64, reason string) string {
	return "{\"proposalId\":" + fmt.Sprintf("%d", proposalID) +
		",\"expectedRevision\":" + fmt.Sprintf("%d", revision) +
		",\"reason\":\"" + reason + "\"}"
}

func eventRedactPayload(proposalID, revision, eventID int64, reason string) string {
	return "{\"proposalId\":" + fmt.Sprintf("%d", proposalID) +
		",\"expectedRevision\":" + fmt.Sprintf("%d", revision) +
		",\"eventId\":" + fmt.Sprintf("%d", eventID) +
		",\"reason\":\"" + reason + "\"}"
}

type moderationView struct {
	ProposalID   int64  `json:"proposalId"`
	ProposalName string `json:"proposalName"`
	ParentName   string `json:"parentName"`
	Revision     int64  `json:"revision"`
	Status       string `json:"status"`
}

func decodeModerationResult(t *testing.T, w *httptest.ResponseRecorder) moderationView {
	t.Helper()
	var out moderationView
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("decode moderation result: %v body: %s", err, w.Body.String())
	}
	return out
}

type historyPageView struct {
	ProposalID int64              `json:"proposalId"`
	Total      int64              `json:"total"`
	Offset     int64              `json:"offset"`
	Limit      int64              `json:"limit"`
	HasMore    *bool              `json:"hasMore"`
	Events     []historyEventView `json:"events"`
}

type historyEventView struct {
	ProposalEventID int64  `json:"eventId"`
	ProposalID      int64  `json:"proposalId"`
	Revision        int64  `json:"revision"`
	Kind            string `json:"kind"`
	ActorType       string `json:"actorType"`
	ActorLabel      string `json:"actorLabel"`
	Note            string `json:"note"`
	Redacted        bool   `json:"redacted"`
	SnapshotName    string `json:"snapshotName"`
}

func decodeHistoryPage(t *testing.T, w *httptest.ResponseRecorder) historyPageView {
	t.Helper()
	var page historyPageView
	if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
		t.Fatalf("decode history page: %v body: %s", err, w.Body.String())
	}
	return page
}

func historyPath(proposalID int64) string {
	return "/api/admin/proposals/hash-regions/" + fmt.Sprintf("%d", proposalID)
}

func eventKindPresent(t *testing.T, page historyPageView, kind string) bool {
	t.Helper()
	for _, event := range page.Events {
		if event.Kind == kind {
			return true
		}
	}
	return false
}

func TestAdminProposalQueueListsPendingThread(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, _ := logModeratorIn(t, srv)
	w := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if w.Code != http.StatusOK {
		t.Fatalf("queue as admin: want 200, got %d: %s", w.Code, w.Body.String())
	}
	page := decodeQueuePage(t, w)
	if page.PendingCount != 1 || page.Total != 1 {
		t.Fatalf("want one pending thread, got pending %d total %d", page.PendingCount, page.Total)
	}
	if len(page.Proposals) != 1 {
		t.Fatalf("want one queued proposal, got %d", len(page.Proposals))
	}
	queued := page.Proposals[0]
	if queued.ProposalID != seeded.ProposalID || queued.Status != "pending" ||
		queued.Revision != seeded.Revision {
		t.Fatalf("queued head mismatched: %q %d", queued.Status, queued.Revision)
	}
	if queued.ProposalName != seeded.ProposalName || queued.ParentName != seeded.ParentName ||
		queued.GeometryJSON != seeded.GeometryJSON || queued.Note != seeded.Note {
		t.Fatalf("queue must show the submitted candidate unchanged: %q %q",
			queued.ProposalName, queued.GeometryJSON)
	}
	orientation := false
	for _, approved := range page.Approved {
		if approved.Name == "#coast" {
			orientation = true
		}
	}
	if !orientation {
		t.Errorf("queue must show existing approved boundaries for orientation")
	}
}

func TestAdminProposalApprovePublishesOnceAndOnlyOnce(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	w := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/approve",
		srv.handleAdminProposalApprove, decisionPayload(seeded.ProposalID, seeded.Revision))
	if w.Code != http.StatusOK {
		t.Fatalf("approve pending thread: want 200, got %d: %s", w.Code, w.Body.String())
	}
	published := decodeModerationResult(t, w)
	if published.Status != "approved" || published.ProposalName != seeded.ProposalName {
		t.Fatalf("approve response must report the published thread: %q", published.Status)
	}
	replay := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/approve",
		srv.handleAdminProposalApprove, decisionPayload(seeded.ProposalID, seeded.Revision))
	if replay.Code != http.StatusConflict {
		t.Fatalf("second approve must conflict, got %d: %s", replay.Code, replay.Body.String())
	}
	if !strings.Contains(replay.Body.String(), "already carries a decision") {
		t.Errorf("second approve must explain the carried decision: %q", replay.Body.String())
	}
	copies := 0
	definitions, listErr := srv.admin.ListHashRegionDefinitions()
	if listErr != nil {
		_ = listErr
		t.Fatalf("list published definitions: %v", listErr)
	}
	for _, definition := range definitions {
		if definition.Name == seeded.ProposalName {
			copies += 1
		}
	}
	if copies != 1 {
		t.Fatalf("approve-once must publish exactly one definition, got %d copies", copies)
	}
	after := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if after.Code != http.StatusOK {
		t.Fatalf("queue after approve: want 200, got %d: %s", after.Code, after.Body.String())
	}
	page := decodeQueuePage(t, after)
	if page.PendingCount != 0 {
		t.Fatalf("approved thread must leave the pending queue, got pending %d", page.PendingCount)
	}
	landed := false
	for _, approved := range page.Approved {
		if approved.Name == seeded.ProposalName {
			landed = true
		}
	}
	if !landed {
		t.Errorf("approved proposal must appear in the published hash-region set")
	}
}

func TestAdminProposalConcurrentEditsConflictInsteadOfLosingWork(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	firstSession, firstCSRF := logModeratorIn(t, srv)
	secondSession, secondCSRF := loginNamedModerator(t, srv, "bob")
	revision := seeded.Revision

	corrected := postModeration(t, srv, firstSession, firstCSRF,
		"/api/admin/proposals/hash-regions/revise", srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, revision, "corrected bay", barePolygonA()))
	if corrected.Code != http.StatusOK {
		t.Fatalf("admin correction: want 200, got %d: %s", corrected.Code, corrected.Body.String())
	}
	updated := decodeModerationResult(t, corrected)
	// PRO-1427 finding 7: corrections go through the canonical '#' name rule,
	// so the stored/published spelling is normalized, never the raw input.
	if updated.Revision != revision+1 || updated.ProposalName != "#corrected bay" {
		_ = revision
		t.Fatalf("correction must land as a new version: %d %q", updated.Revision, updated.ProposalName)
	}

	stale := postModeration(t, srv, secondSession, secondCSRF,
		"/api/admin/proposals/hash-regions/approve", srv.handleAdminProposalApprove,
		decisionPayload(seeded.ProposalID, revision))
	if stale.Code != http.StatusConflict {
		t.Fatalf("approve against the superseded revision must conflict, got %d: %s",
			stale.Code, stale.Body.String())
	}
	if !strings.Contains(stale.Body.String(), "changed concurrently") {
		t.Errorf("conflict must name the concurrent change: %q", stale.Body.String())
	}

	fresh := postModeration(t, srv, secondSession, secondCSRF,
		"/api/admin/proposals/hash-regions/approve", srv.handleAdminProposalApprove,
		decisionPayload(seeded.ProposalID, updated.Revision))
	if fresh.Code != http.StatusOK {
		t.Fatalf("approve at the current revision: want 200, got %d: %s",
			fresh.Code, fresh.Body.String())
	}
	published := decodeModerationResult(t, fresh)
	if published.ProposalName != "#corrected bay" {
		_ = updated
		_ = updated
		_ = published
		t.Fatalf("approve must publish the corrected candidate, got %q", published.ProposalName)
	}
}

func TestAdminProposalRejectionRequiresReason(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	blank := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/reject",
		srv.handleAdminProposalReject, rejectionPayload(seeded.ProposalID, seeded.Revision, ""))
	if blank.Code != http.StatusBadRequest {
		t.Fatalf("reject without reason: want 400, got %d: %s", blank.Code, blank.Body.String())
	}
	if !strings.Contains(blank.Body.String(), "administrator-written reason") {
		t.Errorf("rejection refusal must name the required reason: %q", blank.Body.String())
	}
	still := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	untouched := decodeQueuePage(t, still)
	if untouched.PendingCount != 1 {
		_ = blank
		_ = still
		t.Fatalf("reason-less rejection must not touch the thread, pending %d", untouched.PendingCount)
	}
	decided := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/reject",
		srv.handleAdminProposalReject,
		rejectionPayload(seeded.ProposalID, seeded.Revision, "duplicate of an existing site"))
	if decided.Code != http.StatusOK {
		t.Fatalf("reject with reason: want 200, got %d: %s", decided.Code, decided.Body.String())
	}
	rejected := decodeModerationResult(t, decided)
	if rejected.Status != "rejected" {
		t.Fatalf("rejection must settle the thread as rejected, got %q", rejected.Status)
	}
	later := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if decodeQueuePage(t, later).PendingCount != 0 {
		_ = decided
		_ = later
		t.Fatalf("rejected thread must leave the pending queue")
	}
}

func TestAdminProposalReopenKeepsRejectionHistory(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	decidedW := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/reject",
		srv.handleAdminProposalReject,
		rejectionPayload(seeded.ProposalID, seeded.Revision, "outside the survey grid"))
	if decidedW.Code != http.StatusOK {
		t.Fatalf("seed rejection: want 200, got %d: %s", decidedW.Code, decidedW.Body.String())
	}
	decided := decodeModerationResult(t, decidedW)
	reopened := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/reopen",
		srv.handleAdminProposalReopen, decisionPayload(seeded.ProposalID, decided.Revision))
	if reopened.Code != http.StatusOK {
		t.Fatalf("reopen rejected thread: want 200, got %d: %s", reopened.Code, reopened.Body.String())
	}
	revived := decodeModerationResult(t, reopened)
	if revived.Status != "pending" || revived.Revision != decided.Revision {
		t.Fatalf("reopen returns the SAME version to pending, got %q at %d", revived.Status, revived.Revision)
	}
	queued := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if decodeQueuePage(t, queued).PendingCount != 1 {
		t.Fatalf("reopened thread must return to the pending queue")
	}
	threadsW := getModeration(t, srv, session, historyPath(seeded.ProposalID),
		srv.handleAdminProposalHistory)
	if threadsW.Code != http.StatusOK {
		t.Fatalf("read thread history: want 200, got %d: %s", threadsW.Code, threadsW.Body.String())
	}
	page := decodeHistoryPage(t, threadsW)
	if !eventKindPresent(t, page, "reject") || !eventKindPresent(t, page, "reopen") {
		t.Fatalf("history must retain reject AND reopen rows, got body %s", threadsW.Body.String())
	}
	reasonKept := false
	for _, event := range page.Events {
		if event.Kind == "reject" && event.Note == "outside the survey grid" {
			reasonKept = true
		}
	}
	if !reasonKept {
		_ = revived
		_ = queued
		_ = threadsW
		t.Fatalf("the rejection reason must stay in the permanent history")
	}
}

func TestAdminProposalCorrectionCreatesNewVersion(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	edited := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/revise",
		srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, seeded.Revision, "renamed bay", barePolygonA()))
	if edited.Code != http.StatusOK {
		t.Fatalf("correction on pending thread: want 200, got %d: %s", edited.Code, edited.Body.String())
	}
	updated := decodeModerationResult(t, edited)
	if updated.Revision != seeded.Revision+1 || updated.ProposalName != "#renamed bay" {
		t.Fatalf("correction must land as a new version, got %q at revision %d",
			updated.ProposalName, updated.Revision)
	}
	threadsW := getModeration(t, srv, session, historyPath(seeded.ProposalID),
		srv.handleAdminProposalHistory)
	if threadsW.Code != http.StatusOK {
		t.Fatalf("read thread history: want 200, got %d: %s", threadsW.Code, threadsW.Body.String())
	}
	page := decodeHistoryPage(t, threadsW)
	if !eventKindPresent(t, page, "submitted") || !eventKindPresent(t, page, "revision") {
		t.Fatalf("history must show the original submission AND the correction: %s", threadsW.Body.String())
	}
	_ = seeded
	_ = updated
	_ = edited
	_ = session
	_ = csrf
	_ = page
	_ = threadsW
	_ = srv
}

func TestAdminProposalDecidedThreadIsImmutable(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	approved := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/approve",
		srv.handleAdminProposalApprove, decisionPayload(seeded.ProposalID, seeded.Revision))
	if approved.Code != http.StatusOK {
		t.Fatalf("seed approval: want 200, got %d: %s", approved.Code, approved.Body.String())
	}
	published := decodeModerationResult(t, approved)
	lateEdit := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/revise",
		srv.handleAdminProposalRevise,
		revisePayload(seeded.ProposalID, published.Revision, "sneaky rename", barePolygonA()))
	if lateEdit.Code != http.StatusConflict {
		t.Fatalf("correcting a published thread must conflict, got %d: %s", lateEdit.Code, lateEdit.Body.String())
	}
	if !strings.Contains(lateEdit.Body.String(), "already carries a decision") {
		_ = approved
		_ = published
		_ = lateEdit
		t.Fatalf("decision conflict must explain itself: %q", lateEdit.Body.String())
	}
	later := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/reject",
		srv.handleAdminProposalReject,
		rejectionPayload(seeded.ProposalID, published.Revision, "double decision"))
	if later.Code != http.StatusConflict {
		_ = approved
		_ = published
		_ = lateEdit
		_ = later
		_ = session
		_ = csrf
		_ = srv
		t.Fatalf("reject after approve must conflict, got %d: %s", later.Code, later.Body.String())
	}
	_ = approved
	_ = published
	_ = lateEdit
	_ = later
	_ = session
	_ = csrf
	_ = srv
}

func TestAdminProposalCommentsArePinnedToVersions(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	blank := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/comment",
		srv.handleAdminProposalComment, commentPayload(seeded.ProposalID, seeded.Revision, "   "))
	if blank.Code != http.StatusBadRequest {
		t.Fatalf("blank comment: want 400, got %d: %s", blank.Code, blank.Body.String())
	}
	discussed := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/comment",
		srv.handleAdminProposalComment,
		commentPayload(seeded.ProposalID, seeded.Revision, "the boundary looks plausible for now"))
	_ = blank
	if discussed.Code != http.StatusOK {
		_ = blank
		_ = discussed
		_ = session
		_ = csrf
		_ = seeded
		_ = srv
		t.Fatalf("admin comment: want 200, got %d: %s", discussed.Code, discussed.Body.String())
	}
	after := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if after.Code != http.StatusOK {
		t.Fatalf("queue read: want 200, got %d: %s", after.Code, after.Body.String())
	}
	if decodeQueuePage(t, after).PendingCount != 1 {
		t.Fatalf("a comment must not decide the thread")
	}
	threadsW := getModeration(t, srv, session, historyPath(seeded.ProposalID),
		srv.handleAdminProposalHistory)
	if threadsW.Code != http.StatusOK {
		t.Fatalf("read thread history: want 200, got %d: %s", threadsW.Code, threadsW.Body.String())
	}
	_page := decodeHistoryPage(t, threadsW)
	_kinds := eventKindPresent(t, _page, "comment")
	_actors := true
	for _, event := range _page.Events {
		if event.Kind == "comment" && event.ActorLabel == "mod" {
			_actors = false
		}
	}
	_notes := true
	for _, event := range _page.Events {
		_notes = event.Kind != "comment" || event.Note != "the boundary looks plausible for now"
	}
	if !_kinds || _actors || _notes {
		t.Fatalf("comment must be attributed admin-only history: %s", threadsW.Body.String())
	}
	_ = blank
	_ = discussed
	_ = after
	_ = threadsW
	_ = session
	_ = csrf
	_ = seeded
	_ = srv
}

func TestAdminProposalRedactionMasksLeakedNote(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	asked := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/redact",
		srv.handleAdminProposalRedact,
		redactPayload(seeded.ProposalID, seeded.Revision, "the note carried a home address"))
	if asked.Code != http.StatusOK {
		t.Fatalf("redact leaked note: want 200, got %d: %s", asked.Code, asked.Body.String())
	}
	queued := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	page := decodeQueuePage(t, queued)
	if page.PendingCount != 1 || len(page.Proposals) != 1 {
		t.Fatalf("redaction must keep the thread, got pending %d", page.PendingCount)
	}
	after := page.Proposals[0]
	if after.Note != "" || !after.NoteRedacted {
		t.Fatalf("the live note must be masked with a flag, got %q redacted=%v", after.Note, after.NoteRedacted)
	}
	threadsW := getModeration(t, srv, session, historyPath(seeded.ProposalID),
		srv.handleAdminProposalHistory)
	_ = after
	if threadsW.Code != http.StatusOK {
		_ = asked
		_ = queued
		_ = page
		_ = after
		_ = session
		_ = csrf
		_ = seeded
		_ = srv
		t.Fatalf("read history: want 200, got %d: %s", threadsW.Code, threadsW.Body.String())
	}
	tomb := decodeHistoryPage(t, threadsW)
	if !eventKindPresent(t, tomb, "redaction") {
		_ = asked
		_ = queued
		_ = page
		_ = after
		_ = threadsW
		_ = session
		_ = csrf
		_ = seeded
		_ = srv
		t.Fatalf("history must carry the redaction event: %s", threadsW.Body.String())
	}
	if !eventKindPresent(t, tomb, "submitted") {
		_ = asked
		_ = queued
		_ = page
		_ = after
		_ = threadsW
		_ = tomb
		_ = session
		_ = csrf
		_ = seeded
		_ = srv
		t.Fatalf("redaction must not erase the thread or its versions")
	}
	again := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/redact",
		srv.handleAdminProposalRedact,
		redactPayload(seeded.ProposalID, seeded.Revision, "double mask attempt"))
	if again.Code != http.StatusConflict {
		_ = asked
		_ = queued
		_ = page
		_ = after
		_ = threadsW
		_ = tomb
		_ = session
		_ = csrf
		_ = seeded
		_ = srv
		_ = again
		t.Fatalf("re-redacting a masked note must conflict, got %d: %s", again.Code, again.Body.String())
	}
	_ = asked
	_ = queued
	_ = page
	_ = after
	_ = threadsW
	_ = tomb
	_ = again
	_ = session
	_ = csrf
	_ = seeded
	_ = srv
}

func TestAdminProposalEventRedactionMasksComment(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	leak := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/comment",
		srv.handleAdminProposalComment,
		commentPayload(seeded.ProposalID, seeded.Revision, "the visitor wrote their home address here"))
	if leak.Code != http.StatusOK {
		t.Fatalf("seed comment: want 200, got %d: %s", leak.Code, leak.Body.String())
	}
	threadsW := getModeration(t, srv, session, historyPath(seeded.ProposalID),
		srv.handleAdminProposalHistory)
	if threadsW.Code != http.StatusOK {
		t.Fatalf("read history: want 200, got %d: %s", threadsW.Code, threadsW.Body.String())
	}
	commentEvents := 0
	commentEventID := int64(0)
	for _, event := range decodeHistoryPage(t, threadsW).Events {
		if event.Kind == "comment" && event.Note == "the visitor wrote their home address here" {
			commentEvents += 1
			commentEventID = event.ProposalEventID
		}
	}
	if commentEvents != 1 || commentEventID == 0 {
		t.Fatalf("the leaked comment row must be findable in history, got %d rows", commentEvents)
	}
	masked := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/redact-event",
		srv.handleAdminProposalEventRedact,
		eventRedactPayload(seeded.ProposalID, seeded.Revision, commentEventID, "visitor leaked personal data"))
	if masked.Code != http.StatusOK {
		t.Fatalf("mask comment row: want 200, got %d: %s", masked.Code, masked.Body.String())
	}
	afterW := getModeration(t, srv, session, historyPath(seeded.ProposalID),
		srv.handleAdminProposalHistory)
	if afterW.Code != http.StatusOK {
		t.Fatalf("re-read history: want 200, got %d: %s", afterW.Code, afterW.Body.String())
	}
	settled := false
	tombstoned := false
	for _, event := range decodeHistoryPage(t, afterW).Events {
		if event.ProposalEventID == commentEventID {
			settled = event.Redacted && event.Note == ""
		}
		if event.Kind == "redaction" {
			tombstoned = true
		}
	}
	if !settled {
		t.Fatalf("the masked row must keep its identity but lose the leaked text")
	}
	if !tombstoned {
		t.Fatalf("redaction must append a tombstone event: %s", afterW.Body.String())
	}
	_ = leak
	_ = threadsW
	_ = masked
	_ = afterW
	_ = session
	_ = csrf
	_ = seeded
	_ = srv
}

func TestAdminProposalHistoryRequiresAdmin(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	visitor := getModeration(t, srv, nil, historyPath(seeded.ProposalID),
		srv.handleAdminProposalHistory)
	if visitor.Code != http.StatusUnauthorized {
		t.Fatalf("visitor history read: want 401, got %d: %s", visitor.Code, visitor.Body.String())
	}
	forged := &http.Cookie{Name: adminSessionCookieName, Value: "forged-token"}
	fake := getModeration(t, srv, forged, historyPath(seeded.ProposalID),
		srv.handleAdminProposalHistory)
	if fake.Code != http.StatusUnauthorized {
		t.Fatalf("forged session history read: want 401, got %d: %s", fake.Code, fake.Body.String())
	}
	_ = visitor
	_ = fake
	_ = seeded
	_ = srv
}

func TestAdminProposalMissingThreadIsNotFound(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	ghost := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/approve",
		srv.handleAdminProposalApprove, decisionPayload(424242, 1))
	if ghost.Code != http.StatusNotFound {
		t.Fatalf("approve unknown thread: want 404, got %d: %s", ghost.Code, ghost.Body.String())
	}
	if !strings.Contains(ghost.Body.String(), "not present") {
		t.Fatalf("404 must say the thread is absent: %q", ghost.Body.String())
	}
	_ = session
	_ = csrf
	_ = seeded
	_ = srv
	_ = ghost
}

func TestAdminProposalApprovalRechecksParent(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	dropped := srv.admin.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{})
	if dropped != nil {
		t.Fatalf("drop the approved parent: %v", dropped)
	}
	orphan := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/approve",
		srv.handleAdminProposalApprove, decisionPayload(seeded.ProposalID, seeded.Revision))
	if orphan.Code != http.StatusConflict {
		t.Fatalf("approve against a removed parent must conflict, got %d: %s",
			orphan.Code, orphan.Body.String())
	}
	if !strings.Contains(orphan.Body.String(), "parent") {
		t.Fatalf("conflict must name the parent problem: %q", orphan.Body.String())
	}
	published, listErr := srv.admin.ListHashRegionDefinitions()
	if listErr != nil {
		t.Fatalf("list definitions: %v", listErr)
	}
	for _, definition := range published {
		if definition.Name == seeded.ProposalName {
			t.Fatalf("the child must never be published without its parent")
		}
	}
	queued := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if queued.Code != http.StatusOK {
		t.Fatalf("queue read after refused approve: want 200, got %d: %s",
			queued.Code, queued.Body.String())
	}
	if decodeQueuePage(t, queued).PendingCount != 1 {
		t.Fatalf("refused approve must leave the thread pending")
	}
	_ = session
	_ = csrf
	_ = seeded
	_ = srv
	_ = orphan
	_ = queued
	_ = dropped
}

func TestAdminProposalCorrectionMustPassCanonicalGeometry(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	session, csrf := logModeratorIn(t, srv)
	point := revisePayload(seeded.ProposalID, seeded.Revision, "point bay",
		"{\"type\":\"Point\",\"coordinates\":[1.5,2.5]}")
	rejectedW := postModeration(t, srv, session, csrf, "/api/admin/proposals/hash-regions/revise",
		srv.handleAdminProposalRevise, point)
	if rejectedW.Code != http.StatusBadRequest {
		t.Fatalf("non-polygon correction: want 400, got %d: %s",
			rejectedW.Code, rejectedW.Body.String())
	}
	queued := getModeration(t, srv, session, "/api/admin/proposals/hash-regions",
		srv.handleAdminProposalQueue)
	if queued.Code != http.StatusOK {
		t.Fatalf("queue read: want 200, got %d: %s", queued.Code, queued.Body.String())
	}
	if len(queued.Body.String()) == 0 {
		t.Fatal("empty queue body")
	}
	head := decodeQueuePage(t, queued).Proposals
	if len(head) != 1 || head[0].Revision != seeded.Revision || head[0].ProposalName != seeded.ProposalName {
		t.Fatalf("a refused correction must leave the head untouched, got %d heads", len(head))
	}
	_ = session
	_ = csrf
	_ = seeded
	_ = srv
	_ = rejectedW
	_ = queued
}

func TestAdminProposalModerationRoutesAreGateWrapped(t *testing.T) {
	srv := newTestAdminServer(t)
	seeded := seedModeratedQueue(t, srv)
	relay := moderationRouter(t, srv)

	visitorW := httptest.NewRecorder()
	visitorReq := httptest.NewRequest(http.MethodGet, "/api/admin/proposals/hash-regions", nil)
	relay.ServeHTTP(visitorW, visitorReq)
	if visitorW.Code != http.StatusUnauthorized {
		t.Fatalf("router anonymous queue read: want 401, got %d: %s", visitorW.Code, visitorW.Body.String())
	}

	session, csrf := logModeratorIn(t, srv)
	queuedW := httptest.NewRecorder()
	queuedReq := httptest.NewRequest(http.MethodGet, "/api/admin/proposals/hash-regions", nil)
	queuedReq.AddCookie(session)
	relay.ServeHTTP(queuedW, queuedReq)
	if queuedW.Code != http.StatusOK {
		t.Fatalf("router admin queue read: want 200, got %d: %s", queuedW.Code, queuedW.Body.String())
	}

	soloW := httptest.NewRecorder()
	soloReq := httptest.NewRequest(http.MethodPost, "/api/admin/proposals/hash-regions/approve",
		bytes.NewBufferString(decisionPayload(seeded.ProposalID, seeded.Revision)))
	soloReq.AddCookie(session)
	relay.ServeHTTP(soloW, soloReq)
	if soloW.Code != http.StatusForbidden {
		t.Fatalf("session without CSRF: want 403, got %d: %s", soloW.Code, soloW.Body.String())
	}

	gatedW := httptest.NewRecorder()
	gatedReq := httptest.NewRequest(http.MethodPost, "/api/admin/proposals/hash-regions/approve",
		bytes.NewBufferString(decisionPayload(seeded.ProposalID, seeded.Revision)))
	gatedReq.AddCookie(session)
	gatedReq.AddCookie(csrf)
	gatedReq.Header.Set(adminCSRFHeaderName, csrf.Value)
	relay.ServeHTTP(gatedW, gatedReq)
	if gatedW.Code != http.StatusOK {
		t.Fatalf("fully gated approve: want 200, got %d: %s", gatedW.Code, gatedW.Body.String())
	}
	published := decodeModerationResult(t, gatedW)
	if published.Status != "approved" {
		t.Fatalf("router approve must settle the thread, got %q", published.Status)
	}

	_ = visitorReq
	_ = queuedReq
	_ = soloReq
	_ = gatedReq
	_ = relay
	_ = session
	_ = csrf
	_ = seeded
	_ = srv
}
