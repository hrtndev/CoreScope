package main

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/mux"
	"github.com/meshcore-analyzer/admindb"
)

// PRO-1427 finding 12: the registered proposal surfaces must be proven by
// ACTIVE BEHAVIOR, not source-shape confidence. These journeys run against
// the FULL REGISTERED ROUTER (Server.RegisterRoutes — every route with its
// real requireAdmin/requireCSRF wrapping), a real admin.db and a real
// httptest server over real HTTP, with a cookie jar that keeps the exact
// Set-Cookie semantics browsers rely on (HttpOnly session, readable CSRF).
// A moderation route that lost its registration, its auth gate or its CSRF
// gate in routes.go fails HERE — handler-level contract tests that wire
// their own routers cannot see that class of breakage.

type proposalJourney struct {
	t      *testing.T
	server *httptest.Server
	admin  *admindb.Store
	jar    *cookiejar.Jar
	client *http.Client
}

func newProposalJourney(t *testing.T) *proposalJourney {
	t.Helper()
	db := setupTestDB(t)
	cfg := &Config{Port: 3000}
	srv := NewServer(db, cfg, NewHub())
	adminStore, err := admindb.Open(filepath.Join(t.TempDir(), "admin.db"))
	if err != nil {
		t.Fatalf("admindb.Open: %v", err)
	}
	t.Cleanup(func() { adminStore.Close() })
	srv.admin = adminStore
	// The anonymous admission window is shared process state; clear it so a
	// journey's submissions never inherit another test's budget.
	srv.resetPublicProposalAdmission()

	router := mux.NewRouter()
	srv.RegisterRoutes(router)
	// Static serving mirrors main.go: the real public/ frontend files and the
	// pretty admin URL aliases, so "the registered page is actually served"
	// is part of the proof.
	publicRoot, rootErr := filepath.Abs(filepath.Join("..", "..", "public"))
	if rootErr != nil {
		t.Fatalf("resolve public root: %v", rootErr)
	}
	router.HandleFunc("/admin/login", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(publicRoot, "admin", "login.html"))
	}).Methods("GET")
	router.HandleFunc("/admin/hash-regions", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(publicRoot, "admin", "hash-regions.html"))
	}).Methods("GET")
	router.HandleFunc("/admin/region-proposals", func(w http.ResponseWriter, r *http.Request) {
		http.ServeFile(w, r, filepath.Join(publicRoot, "admin", "region-proposals.html"))
	}).Methods("GET")
	router.PathPrefix("/").Handler(
		spaHandler(publicRoot, http.FileServer(http.Dir(publicRoot))))

	ts := httptest.NewServer(router)
	t.Cleanup(ts.Close)
	jar, jarErr := cookiejar.New(nil)
	if jarErr != nil {
		t.Fatalf("cookiejar: %v", jarErr)
	}
	return &proposalJourney{
		t: t, server: ts, admin: adminStore, jar: jar,
		client: &http.Client{Jar: jar, Timeout: 15 * time.Second},
	}
}

// visit performs a real HTTP request against the registered router and
// returns status + body. Cookie persistence is left entirely to the jar —
// no hand-carried headers — so cookie Path/Secure/HttpOnly regressions are
// behavior this test would catch. When csrfHeader is set the X-CSRF-Token
// header is echoed from the jar exactly as the admin frontend does.
func (j *proposalJourney) visit(method, path, body string, csrfHeader bool) (int, []byte) {
	j.t.Helper()
	var reader io.Reader
	if body != "" {
		reader = strings.NewReader(body)
	}
	req, reqErr := http.NewRequest(method, j.server.URL+path, reader)
	if reqErr != nil {
		j.t.Fatalf("build request %s %s: %v", method, path, reqErr)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if csrfHeader {
		for _, cookie := range j.jar.Cookies(j.mustURL(path)) {
			if cookie.Name == adminCSRFCookieName {
				req.Header.Set(adminCSRFHeaderName, cookie.Value)
				break
			}
		}
	}
	resp, doErr := j.client.Do(req)
	if doErr != nil {
		j.t.Fatalf("%s %s: %v", method, path, doErr)
	}
	defer resp.Body.Close()
	payload, readErr := io.ReadAll(resp.Body)
	if readErr != nil {
		j.t.Fatalf("read body %s %s: %v", method, path, readErr)
	}
	return resp.StatusCode, payload
}

func (j *proposalJourney) mustURL(path string) *url.URL {
	j.t.Helper()
	parsed, parseErr := url.Parse(j.server.URL + path)
	if parseErr != nil {
		j.t.Fatalf("parse url %s: %v", path, parseErr)
	}
	return parsed
}

func (j *proposalJourney) seedAdmin(username string) {
	j.t.Helper()
	if _, err := j.admin.CreateAdmin(username, "correct horse battery staple", admindb.RoleSuperAdmin, nil); err != nil {
		j.t.Fatalf("CreateAdmin %s: %v", username, err)
	}
}

func (j *proposalJourney) login(username string) {
	j.t.Helper()
	status, body := j.visit(http.MethodPost, "/api/admin/login",
		fmt.Sprintf(`{"username":%q,"password":"correct horse battery staple"}`, username), false)
	if status != http.StatusOK {
		j.t.Fatalf("admin login %s: want 200, got %d: %s", username, status, body)
	}
}

func (j *proposalJourney) submitProposal(name, note, geometryJSON, submissionKey string) (int, publicRegionProposalSubmissionResponse) {
	j.t.Helper()
	payload, marshalErr := json.Marshal(publicRegionProposalRequest{
		Name: name, Note: note, Geometry: json.RawMessage(geometryJSON), SubmissionKey: submissionKey,
	})
	if marshalErr != nil {
		j.t.Fatalf("encode submission: %v", marshalErr)
	}
	status, body := j.visit(http.MethodPost, "/api/proposals/hash-regions", string(payload), false)
	var decoded publicRegionProposalSubmissionResponse
	if status == http.StatusOK {
		if decodeErr := json.Unmarshal(body, &decoded); decodeErr != nil {
			j.t.Fatalf("decode submission response: %v body=%s", decodeErr, body)
		}
	}
	return status, decoded
}

func (j *proposalJourney) queue(query string) (int, adminProposalQueuePage) {
	j.t.Helper()
	status, body := j.visit(http.MethodGet, "/api/admin/proposals/hash-regions?"+query, "", false)
	var page adminProposalQueuePage
	if status == http.StatusOK {
		if decodeErr := json.Unmarshal(body, &page); decodeErr != nil {
			j.t.Fatalf("decode queue page: %v body=%s", decodeErr, body)
		}
	}
	return status, page
}

func (j *proposalJourney) history(proposalID int64, query string) (int, adminProposalHistoryPage) {
	j.t.Helper()
	status, body := j.visit(http.MethodGet,
		fmt.Sprintf("/api/admin/proposals/hash-regions/%d?%s", proposalID, query), "", false)
	var page adminProposalHistoryPage
	if status == http.StatusOK {
		if decodeErr := json.Unmarshal(body, &page); decodeErr != nil {
			j.t.Fatalf("decode history page: %v body=%s", decodeErr, body)
		}
	}
	return status, page
}

func (j *proposalJourney) moderate(action string, payload moderationRequest) (int, adminProposalModerationResult) {
	j.t.Helper()
	encoded, marshalErr := json.Marshal(payload)
	if marshalErr != nil {
		j.t.Fatalf("encode %s payload: %v", action, marshalErr)
	}
	status, body := j.visit(http.MethodPost, "/api/admin/proposals/hash-regions/"+action, string(encoded), true)
	var result adminProposalModerationResult
	if status == http.StatusOK {
		if decodeErr := json.Unmarshal(body, &result); decodeErr != nil {
			j.t.Fatalf("decode %s response: %v body=%s", action, decodeErr, body)
		}
	}
	return status, result
}

// TestFullStackVisitorSubmissionsMintDistinctThreads is the registered-router
// proof of the visitor-side idempotency contract (finding 1): two distinct
// candidates mint two pending threads, an identical lost-response retry mints
// exactly one, and a replay of the ORIGINAL submitted payload after a private
// admin revision keeps acknowledging the stable submission record. Every hop
// rides the registered POST/GET routes — not handler calls.
func TestFullStackVisitorSubmissionsMintDistinctThreads(t *testing.T) {
	j := newProposalJourney(t)
	j.seedAdmin("journey-admin")

	firstStatus, first := j.submitProposal("journey first bay", "", barePolygonA(), "key-first")
	if firstStatus != http.StatusOK || first.Status != "pending" || first.Revision != 1 {
		t.Fatalf("first submission: status=%d body=%+v", firstStatus, first)
	}
	retryStatus, retry := j.submitProposal("journey first bay", "", barePolygonA(), "key-first")
	if retryStatus != http.StatusOK || retry.ProposalID != first.ProposalID {
		t.Fatalf("identical retry must reuse the thread: status=%d got=%+v want id=%d",
			retryStatus, retry, first.ProposalID)
	}
	secondStatus, second := j.submitProposal("journey second cove", "", barePolygonB(), "key-second")
	if secondStatus != http.StatusOK || second.ProposalID == first.ProposalID {
		t.Fatalf("distinct candidate must mint its own thread: status=%d got=%+v", secondStatus, second)
	}

	j.login("journey-admin")
	if status, result := j.moderate("revise", moderationRequest{
		ProposalID: first.ProposalID, ExpectedRevision: 1,
		ProposalName: "#renamed-journey-first", Note: "admin correction",
		Geometry: json.RawMessage(barePolygonA()),
	}); status != http.StatusOK {
		t.Fatalf("private admin revise: status=%d result=%+v", status, result)
	}

	replayStatus, replay := j.submitProposal("journey first bay", "", barePolygonA(), "key-first")
	if replayStatus != http.StatusOK {
		t.Fatalf("replay of the original payload after a private revision must be acknowledged: status=%d", replayStatus)
	}
	if replay.ProposalID != first.ProposalID || replay.ProposalName != "#journey first bay" || replay.Revision != 1 {
		t.Fatalf("public replay leaked private moderation state or minted a thread: %+v want id=%d name=#journey first bay revision=1",
			replay, first.ProposalID)
	}

	_, queue := j.queue("status=pending")
	if queue.PendingCount != 2 || queue.Total != 2 {
		t.Fatalf("three visitor submissions over one thread must leave exactly two pending: %+v", queue)
	}
}

// TestFullStackQueueFilterPaginationAndHistoryContinuation proves the admin
// window behaviors through REGISTERED routes only: an unauthenticated queue
// or history read is refused (the requireAdmin gate lives in routes.go), the
// status filter partitions decided threads, offset pagination pages through
// more threads than one window holds, and a thread with >100 permanent
// events is readable completely via offset continuation.
func TestFullStackQueueFilterPaginationAndHistoryContinuation(t *testing.T) {
	j := newProposalJourney(t)

	// The registered gate itself: no session cookie in the jar yet.
	if status, _ := j.queue("status=pending"); status != http.StatusUnauthorized {
		t.Fatalf("anonymous queue read through the registered route: want 401, got %d", status)
	}
	if status, body := j.visit(http.MethodGet, "/api/admin/proposals/hash-regions/1", "", false); status != http.StatusUnauthorized {
		t.Fatalf("anonymous history read through the registered route: want 401, got %d: %s", status, body)
	}

	j.seedAdmin("window-admin")
	j.login("window-admin")

	if err := j.admin.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{
		{Name: "#journey-coast", GeometryJSON: barePolygonB()},
	}); err != nil {
		t.Fatalf("seed approved definitions: %v", err)
	}

	const threadCount = 3
	for i := 0; i < threadCount; i++ {
		status, _ := j.submitProposal(
			fmt.Sprintf("journey window region %d", i), "", barePolygonA(),
			fmt.Sprintf("key-window-%d", i))
		if status != http.StatusOK {
			t.Fatalf("seed submission %d: want 200, got %d", i, status)
		}
	}
	_, pendingQueue := j.queue("status=pending")
	if pendingQueue.Total != threadCount || len(pendingQueue.Proposals) != threadCount {
		t.Fatalf("pending window: %+v", pendingQueue)
	}
	// Paginate the registered queue at limit=2 and walk every window.
	var paged []adminProposalThreadView
	for offset := int64(0); ; offset += 2 {
		status, page := j.queue(fmt.Sprintf("status=pending&limit=2&offset=%d", offset))
		if status != http.StatusOK {
			t.Fatalf("paged queue at offset %d: want 200, got %d", offset, status)
		}
		paged = append(paged, page.Proposals...)
		if !page.HasMore {
			break
		}
	}
	if len(paged) != threadCount {
		t.Fatalf("registered queue pagination must cover every thread: got %d of %d", len(paged), threadCount)
	}

	target := pendingQueue.Proposals[0]

	// Enough attributed comments to push one thread past the 100-event
	// default history window (submission + reject + 99 comments = 101).
	// Comments require the head revision the caller read, so they are
	// seeded while the thread is still pending at its only revision.
	for i := 0; i < 99; i++ {
		status, _ := j.moderate("comment", moderationRequest{
			ProposalID: target.ProposalID, ExpectedRevision: target.Revision,
			Comment: fmt.Sprintf("journey discussion note %03d", i),
		})
		if status != http.StatusOK {
			t.Fatalf("seed comment %d: status=%d", i, status)
		}
	}

	rejectStatus, _ := j.moderate("reject", moderationRequest{
		ProposalID: target.ProposalID, ExpectedRevision: target.Revision,
		Reason: "duplicate of the journey coast",
	})
	if rejectStatus != http.StatusOK {
		t.Fatalf("reject seed thread: status=%d", rejectStatus)
	}

	_, firstPage := j.history(target.ProposalID, "")
	if firstPage.Total <= 100 {
		t.Fatalf("fixture must exceed the default history window: total=%d", firstPage.Total)
	}
	if !firstPage.HasMore || len(firstPage.Events) != 100 {
		t.Fatalf("default history window: hasMore=%v events=%d total=%d",
			firstPage.HasMore, len(firstPage.Events), firstPage.Total)
	}
	collected := append([]adminProposalEventView(nil), firstPage.Events...)
	for offset := int64(len(firstPage.Events)); ; offset += 200 {
		status, page := j.history(target.ProposalID, fmt.Sprintf("limit=200&offset=%d", offset))
		if status != http.StatusOK {
			t.Fatalf("history continuation at offset %d: want 200, got %d", offset, status)
		}
		collected = append(collected, page.Events...)
		if !page.HasMore {
			break
		}
	}
	if int64(len(collected)) != firstPage.Total {
		t.Fatalf("registered history continuation must reach every event: got %d of %d",
			len(collected), firstPage.Total)
	}

	// The decided thread stays reachable through the registered filter, and
	// reopening returns it to pending at the SAME revision.
	_, rejectedWindow := j.queue("status=rejected")
	if rejectedWindow.Status != "rejected" || rejectedWindow.Total < 1 {
		t.Fatalf("rejected window must contain the settled thread: %+v", rejectedWindow)
	}
	foundRejected := false
	for _, thread := range rejectedWindow.Proposals {
		if thread.ProposalID == target.ProposalID && thread.Status == "rejected" {
			foundRejected = true
		}
	}
	if !foundRejected {
		t.Fatalf("settled thread missing from the registered rejected window: %+v", rejectedWindow.Proposals)
	}
	reopenStatus, reopened := j.moderate("reopen", moderationRequest{
		ProposalID: target.ProposalID, ExpectedRevision: target.Revision,
	})
	if reopenStatus != http.StatusOK || reopened.Status != "pending" || reopened.Revision != target.Revision {
		t.Fatalf("registered reopen must return the thread to pending at the same revision: status=%d got=%+v",
			reopenStatus, reopened)
	}
}

// TestFullStackApprovePublishesOnceAndEditorCannotEraseIt is the registered
// proof of the approve/publish boundary end to end: approving through the
// registered POST publishes exactly one definition into the public
// /api/config/hash-region-definitions feed AND the persistent approved set,
// a replay conflicts without duplicating, and an editor save composed from a
// pre-approval snapshot conflicts instead of silently erasing the just
// published region (finding 9 over the registered PUT).
func TestFullStackApprovePublishesOnceAndEditorCannotEraseIt(t *testing.T) {
	j := newProposalJourney(t)
	j.seedAdmin("publish-admin")

	if err := j.admin.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{
		{Name: "#journey-parent", GeometryJSON: barePolygonB()},
	}); err != nil {
		t.Fatalf("seed approved parent: %v", err)
	}
	submitStatus, submitted := j.submitProposal("journey publish bay", "", barePolygonA(), "key-publish")
	if submitStatus != http.StatusOK {
		t.Fatalf("visitor submission: want 200, got %d", submitStatus)
	}
	// The public cleaner only prepends the missing "#"; it never rewrites
	// spaces. The thread and the published definition carry "#journey
	// publish bay" exactly as submitted plus the hash prefix.
	const publishedName = "#journey publish bay"
	if submitted.ProposalName != publishedName {
		t.Fatalf("submission response should carry the normalized name: got %q", submitted.ProposalName)
	}

	j.login("publish-admin")

	// Editor snapshot loaded BEFORE the approval — the one-page review+editor
	// flow carries only #journey-parent and its saveRevision token.
	snapStatus, snapshot := j.visit(http.MethodGet, "/api/admin/hash-regions", "", false)
	if snapStatus != http.StatusOK {
		t.Fatalf("editor GET: want 200, got %d", snapStatus)
	}

	approveStatus, _ := j.moderate("approve", moderationRequest{
		ProposalID: submitted.ProposalID, ExpectedRevision: submitted.Revision,
	})
	if approveStatus != http.StatusOK {
		t.Fatalf("registered approve: want 200, got %d", approveStatus)
	}

	definitions, listErr := j.admin.ListHashRegionDefinitions()
	if listErr != nil {
		t.Fatalf("read approved set: %v", listErr)
	}
	publishedNames := map[string]bool{}
	for _, definition := range definitions {
		publishedNames[definition.Name] = true
	}
	if !publishedNames[publishedName] || !publishedNames["#journey-parent"] {
		t.Fatalf("approve must publish exactly the proposed definition alongside its parent: %v", publishedNames)
	}

	// The public feed the frontend actually consumes now carries the new
	// region — registered GET, no auth.
	feedStatus, feedBody := j.visit(http.MethodGet, "/api/config/hash-region-definitions", "", false)
	if feedStatus != http.StatusOK {
		t.Fatalf("public definitions feed: want 200, got %d", feedStatus)
	}
	if !strings.Contains(string(feedBody), publishedName) {
		t.Fatalf("approved region missing from the public definitions feed: %s", feedBody)
	}

	// A replay conflicts and never duplicates the published definition.
	replayStatus, _ := j.moderate("approve", moderationRequest{
		ProposalID: submitted.ProposalID, ExpectedRevision: submitted.Revision,
	})
	if replayStatus == http.StatusOK {
		t.Fatalf("re-approving a settled thread through the registered route must not succeed again")
	}
	definitionsAfterReplay, _ := j.admin.ListHashRegionDefinitions()
	if len(definitionsAfterReplay) != len(definitions) {
		t.Fatalf("approve replay duplicated the approved set: %d -> %d",
			len(definitions), len(definitionsAfterReplay))
	}

	// The stale editor save from the pre-approval snapshot must conflict over
	// the registered PUT (CSRF header echoed from the jar) instead of erasing.
	saveStatus, saveBody := j.visit(http.MethodPut, "/api/admin/hash-regions", string(snapshot), true)
	if saveStatus != http.StatusConflict {
		t.Fatalf("stale editor save after approval through the registered PUT: want 409, got %d: %s",
			saveStatus, saveBody)
	}
	definitionsAfterSave, _ := j.admin.ListHashRegionDefinitions()
	stillPublished := false
	for _, definition := range definitionsAfterSave {
		if definition.Name == publishedName {
			stillPublished = true
		}
	}
	if !stillPublished {
		t.Fatalf("a conflicted editor save erased the just-approved region: %v", definitionsAfterSave)
	}
}

// TestFullStackRedactionTombstonesReadBackThroughRegisteredRoutes proves the
// two narrow redactions over the registered CSRF-wrapped POSTs and reads the
// tombstones back through the registered queue/history GETs — the exact pair
// the admin UI consumes. Masked free text never returns; the row keeps its
// identity and the reason survives in permanent history.
func TestFullStackRedactionTombstonesReadBackThroughRegisteredRoutes(t *testing.T) {
	j := newProposalJourney(t)
	j.seedAdmin("redact-admin")

	const secretNote = "call me at 555-0142 about this bay"
	if status, _ := j.submitProposal("journey redaction bay", secretNote, barePolygonA(), "key-redact"); status != http.StatusOK {
		t.Fatalf("visitor submission with contact note: want 200, got %d", status)
	}

	j.login("redact-admin")
	_, pendingQueue := j.queue("status=pending")
	if len(pendingQueue.Proposals) != 1 {
		t.Fatalf("expected one pending thread, got %+v", pendingQueue.Proposals)
	}
	target := pendingQueue.Proposals[0]
	if target.Note != secretNote {
		t.Fatalf("submitted note must reach the queue verbatim before redaction: %q", target.Note)
	}

	// CSRF gate on a registered mutation: no X-CSRF-Token header.
	badCSRFStatus, _ := j.visit(http.MethodPost, "/api/admin/proposals/hash-regions/redact",
		fmt.Sprintf(`{"proposalId":%d,"expectedRevision":%d,"reason":"contact leaked"}`,
			target.ProposalID, target.Revision), false)
	if badCSRFStatus != http.StatusForbidden {
		t.Fatalf("registered redaction without the CSRF header: want 403, got %d", badCSRFStatus)
	}

	redactStatus, _ := j.moderate("redact", moderationRequest{
		ProposalID: target.ProposalID, ExpectedRevision: target.Revision,
		Reason: "visitor phone number removed",
	})
	if redactStatus != http.StatusOK {
		t.Fatalf("head-note redaction: want 200, got %d", redactStatus)
	}

	_, queueAfter := j.queue("status=pending")
	headRedacted := false
	for _, thread := range queueAfter.Proposals {
		if thread.ProposalID != target.ProposalID {
			continue
		}
		if !thread.NoteRedacted || strings.Contains(thread.Note, "555-0142") {
			t.Fatalf("queue readback must show the redacted head note without the masked text: %+v", thread)
		}
		headRedacted = true
	}
	if !headRedacted {
		t.Fatalf("redacted thread missing from the pending window: %+v", queueAfter.Proposals)
	}

	_, history := j.history(target.ProposalID, "")
	submittedEventID := int64(0)
	reasonSeen := false
	for _, event := range history.Events {
		if event.Kind == "submitted" {
			submittedEventID = event.ProposalEventID
		}
		if event.Kind == "redaction" && strings.Contains(event.Note, "phone number") {
			reasonSeen = true
		}
	}
	if !reasonSeen {
		t.Fatalf("the redaction reason must stay readable in permanent history: %+v", history.Events)
	}
	if submittedEventID == 0 {
		t.Fatalf("submission event missing from registered history: %+v", history.Events)
	}

	eventRedactStatus, _ := j.moderate("redact-event", moderationRequest{
		ProposalID: target.ProposalID, ExpectedRevision: target.Revision + 1,
		ProposalEventID: submittedEventID, Reason: "submitted note masked too",
	})
	if eventRedactStatus != http.StatusOK {
		t.Fatalf("event redaction: want 200, got %d", eventRedactStatus)
	}

	_, historyAfter := j.history(target.ProposalID, "")
	masked := false
	for _, event := range historyAfter.Events {
		if event.ProposalEventID != submittedEventID {
			continue
		}
		if !event.Redacted || strings.Contains(event.Note, "555-0142") {
			t.Fatalf("masked event must keep identity and lose only the free text: %+v", event)
		}
		masked = true
	}
	if !masked {
		t.Fatalf("submitted event missing after redaction: %+v", historyAfter.Events)
	}

	// Masking an already-masked row conflicts instead of silently re-writing.
	doubleStatus, _ := j.moderate("redact-event", moderationRequest{
		ProposalID: target.ProposalID, ExpectedRevision: target.Revision + 1,
		ProposalEventID: submittedEventID, Reason: "second attempt",
	})
	if doubleStatus == http.StatusOK {
		t.Fatalf("re-masking an already masked event must conflict, not silently succeed")
	}
}

// TestFullStackAdminPageServesRegisteredProposalUI asserts the registered
// server actually serves the admin review page (the pretty /admin/region-proposals
// alias and its script) — the premise of the browser journey. If the alias or
// the static root stops serving, a Chromium lane would silently test nothing.
func TestFullStackAdminPageServesRegisteredProposalUI(t *testing.T) {
	j := newProposalJourney(t)
	status, body := j.visit(http.MethodGet, "/admin/region-proposals", "", false)
	if status != http.StatusOK {
		t.Fatalf("registered /admin/region-proposals alias: want 200, got %d", status)
	}
	if !strings.Contains(string(body), "proposal-review-section") {
		t.Fatalf("served admin page lacks the proposal review section: %d bytes", len(body))
	}
	editorStatus, editorBody := j.visit(http.MethodGet, "/admin/hash-regions", "", false)
	if editorStatus != http.StatusOK || strings.Contains(string(editorBody), "proposal-review-section") {
		t.Fatalf("Regions editor must remain served separately without the review queue: status=%d", editorStatus)
	}
	scriptStatus, scriptBody := j.visit(http.MethodGet, "/admin/hash-regions.js", "", false)
	if scriptStatus != http.StatusOK || !strings.Contains(string(scriptBody), "proposalQueuePath") {
		t.Fatalf("registered admin proposal script not served: status=%d len=%d", scriptStatus, len(scriptBody))
	}
	pageStatus, pageBody := j.visit(http.MethodGet, "/", "", false)
	if pageStatus != http.StatusOK || len(pageBody) == 0 {
		t.Fatalf("SPA shell not served at /: status=%d", pageStatus)
	}
}
