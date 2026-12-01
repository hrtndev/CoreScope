package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/meshcore-analyzer/admindb"
)

// Contract tests for the public hash-region proposal submission path
// (PRO-1427 slice 2): one bounded server-side parser shared by upload and
// paste payloads, canonical geometry validation reused from
// hash_region_definitions.go, Feature/FeatureCollection wrappers stripped of
// unrelated properties before permanent storage, and a confirmation that
// states approval is pending.

func polygonRingA() string {
	return "[[[1.0,1.0],[2.0,1.0],[2.0,2.0],[1.0,2.0],[1.0,1.0]]]"
}

func polygonRingB() string {
	return "[[[5.0,5.0],[6.0,5.0],[6.0,6.0],[5.0,6.0],[5.0,5.0]]]"
}

func polygonRingC() string {
	return "[[[9.0,9.0],[10.0,9.0],[10.0,10.0],[9.0,10.0],[9.0,9.0]]]"
}

func barePolygonA() string {
	return "{\"type\":\"Polygon\",\"coordinates\":" + polygonRingA() + "}"
}

func barePolygonB() string {
	return "{\"type\":\"Polygon\",\"coordinates\":" + polygonRingB() + "}"
}

func TestUnwrapPublicGeoJSONStripsFeatureProperties(t *testing.T) {
	secret := "call me at 555-1234"
	diary := "secret diary text"
	pasted := "{" +
		"\"type\":\"Feature\"," +
		"\"properties\":{\"contact\":\"" + secret + "\",\"source\":\"" + diary + "\"}," +
		"\"geometry\":{\"type\":\"Polygon\",\"coordinates\":" + polygonRingA() + "}}"
	candidate, cleanErr := cleanPublicRegionProposalSubmission(
		"bay area", "", "watch this area", json.RawMessage(pasted))
	if cleanErr != nil {
		t.Fatalf("clean: %v", cleanErr)
	}
	if strings.Contains(candidate.GeometryJSON, secret) ||
		(strings.Contains(candidate.GeometryJSON, diary)) {
		t.Errorf("stripped properties leaked: %q", candidate.GeometryJSON)
	}
	if !strings.HasPrefix(candidate.GeometryJSON, "{\"type\":\"Polygon\"") {
		t.Errorf("want bare Polygon canonical, got %q", candidate.GeometryJSON)
	}
}

func TestPublicProposalGeoJSONRejectsNestedFeatureWrappers(t *testing.T) {
	feature := `{"type":"Feature","geometry":` + barePolygonA() + `}`
	nested := `{"type":"Feature","geometry":{"type":"Feature","geometry":` + barePolygonB() + `}}`
	for _, tt := range []struct {
		name string
		body string
	}{
		{"standalone", nested},
		{"collection member", `{"type":"FeatureCollection","features":[` + feature + `,` + nested + `]}`},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, err := validatePublicProposalGeometry(json.RawMessage(tt.body))
			if err == nil {
				t.Fatal("Feature.geometry must be a geometry, not another Feature")
			}
		})
	}
}

func TestUnwrapPublicGeoJSONFeatureCollectionMergesMembers(t *testing.T) {
	one := "{\"type\":\"FeatureCollection\",\"features\":[" +
		barePolygonA() + "]}"
	merged, mergeErr := cleanPublicRegionProposalSubmission(
		"merged bay", "", "", json.RawMessage(one))
	if mergeErr != nil {
		t.Fatalf("merge clean: %v", mergeErr)
	}
	if !strings.HasPrefix(merged.GeometryJSON, "{\"type\":\"Polygon\"") {
		t.Errorf("single feature stays Polygon, got %q", merged.GeometryJSON)
	}
}

func TestUnwrapPublicGeoJSONFeatureCollectionMergesMultipleMembers(t *testing.T) {
	second := "{\"type\":\"Feature\",\"properties\":{\"x\":\"y\"},\"geometry\":" +
		"{\"type\":\"Polygon\",\"coordinates\":" + polygonRingB() + "}}"
	collection := "{\"type\":\"FeatureCollection\",\"features\":[" +
		barePolygonA() + "," + second + "]}"
	merged, mergeErr := cleanPublicRegionProposalSubmission(
		"two bays", "", "", json.RawMessage(collection))
	if mergeErr != nil {
		t.Fatalf("two-member clean: %v", mergeErr)
	}
	if !strings.HasPrefix(merged.GeometryJSON, "{\"type\":\"MultiPolygon\"") {
		t.Errorf("two members must merge into MultiPolygon, got %q", merged.GeometryJSON)
	}
}

func TestPublicProposalCollectionRejectsEmptyMultiPolygonMembers(t *testing.T) {
	for _, coordinates := range []string{"null", "[]"} {
		t.Run(coordinates, func(t *testing.T) {
			srv := newTestAdminServer(t)
			srvWithRouter := NewServer(setupTestDB(t), &Config{}, NewHub())
			srvWithRouter.admin = srv.admin
			router := mux.NewRouter()
			srvWithRouter.RegisterRoutes(router)
			collection := `{"type":"FeatureCollection","features":[{"type":"Feature","geometry":` +
				barePolygonA() + `},{"type":"Feature","geometry":{"type":"MultiPolygon","coordinates":` + coordinates + `}}]}`
			if _, err := validatePublicProposalGeometry(json.RawMessage(collection)); err == nil {
				t.Error("preview validation accepted an empty MultiPolygon member")
			}
			payload := `{"name":"fixture bay","geometry":` + collection + `,"submissionKey":"fixture-key"}`
			w := httptest.NewRecorder()
			router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/proposals/hash-regions", strings.NewReader(payload)))
			if w.Code != http.StatusBadRequest {
				t.Errorf("registered submission: want 400, got %d: %s", w.Code, w.Body.String())
			}
			count, err := srv.admin.CountHashRegionProposals()
			if err != nil || count != 0 {
				t.Errorf("invalid submission must not create a thread: %d %v", count, err)
			}
		})
	}
}

func TestPublicProposalCollectionAcceptsValidMultiPolygonMember(t *testing.T) {
	srv := newTestAdminServer(t)
	srvWithRouter := NewServer(setupTestDB(t), &Config{}, NewHub())
	srvWithRouter.admin = srv.admin
	router := mux.NewRouter()
	srvWithRouter.RegisterRoutes(router)
	collection := `{"type":"FeatureCollection","features":[{"type":"Feature","geometry":` +
		barePolygonA() + `},{"type":"Feature","geometry":{"type":"MultiPolygon","coordinates":[` + polygonRingB() + `]}}]}`
	if _, err := validatePublicProposalGeometry(json.RawMessage(collection)); err != nil {
		t.Fatalf("preview validation rejected a valid collection: %v", err)
	}
	payload := `{"name":"fixture bay","geometry":` + collection + `,"submissionKey":"fixture-key"}`
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/proposals/hash-regions", strings.NewReader(payload)))
	if w.Code != http.StatusOK || !strings.Contains(w.Body.String(), "approval is pending") {
		t.Fatalf("registered submission confirmation: %d %s", w.Code, w.Body.String())
	}
	count, err := srv.admin.CountHashRegionProposals()
	if err != nil || count != 1 {
		t.Fatalf("valid submission must create one thread: %d %v", count, err)
	}
}

func TestPublicGeoJSONRejectsNonPolygonInput(t *testing.T) {
	nonPolygon := []string{
		"{\"type\":\"Point\",\"coordinates\":[1.5,2.5]}",
		"{\"type\":\"Feature\",\"properties\":{},\"geometry\":" +
			"{\"type\":\"LineString\",\"coordinates\":[[1.0,2.0],[3.0,4.0]]}}",
		"{\"type\":\"FeatureCollection\",\"features\":[" +
			"{\"type\":\"Point\",\"coordinates\":[1.0,2.0]}]}",
	}
	for _, raw := range nonPolygon {
		_, cleanErr := cleanPublicRegionProposalSubmission(
			"non polygon", "", "", json.RawMessage(raw))
		if cleanErr == nil || !strings.Contains(cleanErr.Error(), "Polygon") {
			t.Errorf("want Polygon/MultiPolygon rejection, got %v", cleanErr)
		}
	}
}

func TestPublicGeoJSONRejectsMalformedWrappers(t *testing.T) {
	broken := []string{
		"{\"type\":\"FeatureCollection\",\"features\":[]}",
		"{\"type\":\"Feature\",\"properties\":{}}",
		"{\"type\":\"FeatureCollection\",\"features\":[",
		"{\"type\":\"Feature\",\"geometry\":{\"type\":",
		"\"Feature\",\"coordinates\":[]}}",
		"\"not-json-at-all\"",
		"{\"type\":\"FeatureCollection\",\"features\":[{\"type\":\"Feature\"}]}",
	}
	for _, raw := range broken {
		_, cleanErr := cleanPublicRegionProposalSubmission(
			"malformed", "", "", json.RawMessage(raw))
		if cleanErr == nil {
			t.Errorf("malformed wrapper accepted: %s", raw)
		}
	}
}

func TestPublicProposalSubmissionFieldRules(t *testing.T) {
	geometry := json.RawMessage(barePolygonA())
	_, blankErr := cleanPublicRegionProposalSubmission("", "", "", geometry)
	if blankErr == nil || !strings.Contains(blankErr.Error(), "name is required") {
		t.Errorf("want blank-name rejection, got %v", blankErr)
	}
	_, longErr := cleanPublicRegionProposalSubmission(
		"nonsense name that keeps going past the sixty-four character limit",
		"", "", geometry)
	if longErr == nil || !strings.Contains(longErr.Error(), "exceeds 64") {
		t.Errorf("want long-name rejection, got %v", longErr)
	}
	_, dupErr := cleanPublicRegionProposalSubmission("same", "same", "", geometry)
	if dupErr == nil || !strings.Contains(dupErr.Error(), "own parent") {
		t.Errorf("want own-parent rejection, got %v", dupErr)
	}
	_, noteErr := cleanPublicRegionProposalSubmission(
		"valid name", "", strings.Repeat("x", 2001), geometry)
	if noteErr == nil || !strings.Contains(noteErr.Error(), "exceeds 2000") {
		t.Errorf("want note-length rejection, got %v", noteErr)
	}
}

func TestPublicProposalRecordKeepsQueueSeparateFromApproved(t *testing.T) {
	srv := newTestAdminServer(t)
	store := srv.admin
	if err := store.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{
		{Name: "#existing", GeometryJSON: ""},
	}); err != nil {
		t.Fatalf("seed definitions: %v", err)
	}
	candidate, cleanErr := cleanPublicRegionProposalSubmission(
		"new bay", "", "plain note", json.RawMessage(barePolygonA()))
	if cleanErr != nil {
		t.Fatalf("clean: %v", cleanErr)
	}
	recorded, err := store.RecordHashRegionProposal(
		candidate.Name, candidate.ParentName, candidate.Note,
		candidate.GeometryJSON, "visitor-one")
	if err != nil {
		t.Fatalf("record: %v", err)
	}
	if recorded.ProposalName != "#new bay" || recorded.Status != "pending" {
		t.Errorf("record shape: %s %s", recorded.ProposalName, recorded.Status)
	}
	resubmitted, err := store.RecordHashRegionProposal(
		candidate.Name, candidate.ParentName, candidate.Note,
		candidate.GeometryJSON, "visitor-one")
	if err != nil || resubmitted.ProposalID != recorded.ProposalID {
		t.Errorf("idempotent resubmission: %v", err)
	}
	_, takenErr := store.RecordHashRegionProposal(
		candidate.Name, candidate.ParentName, candidate.Note,
		candidate.GeometryJSON, "visitor-two")
	if !errors.Is(takenErr, admindb.ErrProposalNameTaken) {
		t.Errorf("pending name reuse: %v", takenErr)
	}
	_, approvedErr := store.RecordHashRegionProposal(
		"#existing", "", "", "{\"type\":\"Polygon\",\"coordinates\":"+polygonRingC()+"}",
		"visitor-three")
	if !errors.Is(approvedErr, admindb.ErrProposalNameTaken) {
		t.Errorf("approved name reuse: %v", approvedErr)
	}
	definitions, err := store.ListHashRegionDefinitions()
	if err != nil || len(definitions) != 1 {
		t.Errorf("pending leaked into approved set: %v", err)
	}
	if len(definitions) == 1 && definitions[0].Name != "#existing" {
		t.Errorf("approved set changed: %s", definitions[0].Name)
	}
	pendingCount, countErr := store.CountPendingHashRegionProposals()
	if countErr != nil || pendingCount != 1 {
		t.Errorf("pending queue count: %v", countErr)
	}
	queue, queueErr := store.ListPendingHashRegionProposals(10, 0)
	if queueErr != nil || len(queue) != 1 {
		t.Errorf("pending queue page: %v", queueErr)
	}
}

func TestPublicGeoJSONRejectsOversizedPayload(t *testing.T) {
	junk := strings.Repeat("y", (1<<20)+16)
	oversized := "{\"type\":\"Feature\",\"properties\":{\"raw_source\":\"" + junk + "\"}," +
		"\"geometry\":" + barePolygonA() + "}"
	_, capErr := cleanPublicRegionProposalSubmission(
		"oversized bay", "", "", json.RawMessage(oversized))
	if capErr == nil || !strings.Contains(capErr.Error(), "exceeds") {
		t.Errorf("want byte-cap rejection, got %v", capErr)
	}
}

func TestPublicGeoJSONRejectsRingPositionCap(t *testing.T) {
	var points []string
	for i := 0; i < 4100; i++ {
		shift := float64(i) * 0.0001
		points = append(points, fmt.Sprintf("[%.4f,%.4f]", 1.0+shift, 1.0+shift*0.5))
	}
	closed := "[" + strings.Join(points, ",") + ",[1.0000,1.0000]]"
	raw := "{\"type\":\"Polygon\",\"coordinates\":[" + closed + "]}"
	_, workErr := cleanPublicRegionProposalSubmission(
		"too many vertices bay", "", "", json.RawMessage(raw))
	if workErr == nil || !strings.Contains(workErr.Error(), "too many positions") {
		t.Errorf("want ring-cap rejection, got %v", workErr)
	}
}

func TestPublicGeoJSONRejectsOverlappingMembers(t *testing.T) {
	overlapping := "{\"type\":\"FeatureCollection\",\"features\":[" +
		barePolygonA() + "," + barePolygonA() + "]}"
	_, overlapErr := cleanPublicRegionProposalSubmission(
		"double counted bay", "", "", json.RawMessage(overlapping))
	if overlapErr == nil || !strings.Contains(overlapErr.Error(), "overlap") {
		t.Errorf("want overlapping-member rejection, got %v", overlapErr)
	}
}

func submitPublicProposal(t *testing.T, srv *Server, payload string) *httptest.ResponseRecorder {
	t.Helper()
	recorder := httptest.NewRecorder()
	srv.handlePublicProposalSubmission(recorder, httptest.NewRequest(http.MethodPost,
		"/api/proposals/hash-regions", bytes.NewBufferString(payload)))
	return recorder
}

func TestHandlePublicProposalSubmissionPastesBoundary(t *testing.T) {
	srv := newTestAdminServer(t)
	payload := `{"name":"new bay","note":"plain note","geometry":{"type":"Polygon","coordinates":` +
		polygonRingA() + `},"submissionKey":"visitor-one"}`
	w := submitPublicProposal(t, srv, payload)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	var posted struct {
		Status       string `json:"status"`
		ProposalName string `json:"proposalName"`
		Confirmation string `json:"confirmation"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &posted); err != nil {
		t.Fatalf("decode: %v body: %s", err, w.Body.String())
	}
	if posted.Status != "pending" || posted.ProposalName != "#new bay" {
		t.Errorf("confirmation shape: %s %s", posted.Status, posted.ProposalName)
	}
	if !strings.Contains(posted.Confirmation, "approval is pending") {
		t.Errorf("confirmation text must state approval is pending: %q", posted.Confirmation)
	}
	store := srv.admin
	pendingCount, countErr := store.CountPendingHashRegionProposals()
	if countErr != nil || pendingCount != 1 {
		t.Errorf("pending queue count after submission: %v", countErr)
	}
	approved, listErr := store.ListHashRegionDefinitions()
	if listErr != nil || len(approved) != 0 {
		t.Errorf("pending leaked into approved set: %v", listErr)
	}
	queue, queueErr := store.ListPendingHashRegionProposals(10, 0)
	if queueErr != nil || len(queue) != 1 || queue[0].ProposalName != "#new bay" {
		t.Errorf("pending queue page: %v", queueErr)
	}
}

func TestHandlePublicProposalSubmissionUploadStripsProperties(t *testing.T) {
	srv := newTestAdminServer(t)
	secret := "call me at 555-1234"
	payload := `{"name":"upload bay","note":"pasted wrapper","geometry":` +
		"{\"type\":\"Feature\",\"properties\":{\"contact\":\"" + secret + "\"}," +
		"\"geometry\":" + barePolygonA() + "}" +
		`,"submissionKey":"visitor-one"}`
	w := submitPublicProposal(t, srv, payload)
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	store := srv.admin
	queue, queueErr := store.ListPendingHashRegionProposals(10, 0)
	if queueErr != nil || len(queue) != 1 {
		t.Fatalf("pending queue: %v", queueErr)
	}
	if strings.Contains(queue[0].GeometryJSON, secret) {
		t.Errorf("raw Feature properties persisted in geometry: %q", queue[0].GeometryJSON)
	}
	if !strings.HasPrefix(queue[0].GeometryJSON, "{\"type\":\"Polygon\"") {
		t.Errorf("stored geometry not canonical bare Polygon: %q", queue[0].GeometryJSON)
	}
	if strings.Contains(queue[0].Note, secret) {
		t.Errorf("secret leaked into note: %q", queue[0].Note)
	}
}

func TestHandlePublicProposalSubmissionRejectsInvalidGeometry(t *testing.T) {
	srv := newTestAdminServer(t)
	payload := `{"name":"point bay","geometry":{"type":"Point","coordinates":[1.5,2.5]}}`
	w := submitPublicProposal(t, srv, payload)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", w.Code, w.Body.String())
	}
	var rejected struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rejected); err != nil {
		t.Fatalf("decode: %v body: %s", err, w.Body.String())
	}
	if !strings.Contains(rejected.Error, "Polygon") {
		t.Errorf("want Polygon validation guidance, got %q", rejected.Error)
	}
}

func TestHandlePublicProposalRetryAfterParentRemoval(t *testing.T) {
	srv := newTestAdminServer(t)
	if err := srv.admin.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{{Name: "#parent"}}); err != nil {
		t.Fatal(err)
	}
	body := `{"name":"retired parent child","parentName":"#parent","geometry":` + barePolygonA() + `,"submissionKey":"fixture-replay-key"}`
	first := submitPublicProposal(t, srv, body)
	if first.Code != http.StatusOK {
		t.Fatalf("submit with an approved parent: %d %s", first.Code, first.Body)
	}
	if err := srv.admin.ReplaceHashRegionDefinitions(nil); err != nil {
		t.Fatal(err)
	}
	retry := submitPublicProposal(t, srv, body)
	if retry.Code != http.StatusOK || retry.Body.String() != first.Body.String() {
		t.Fatalf("exact retry must preserve the original acknowledgement after parent removal: %d %s", retry.Code, retry.Body)
	}
	newBody := strings.Replace(body, "retired parent child", "another child", 1)
	if fresh := submitPublicProposal(t, srv, newBody); fresh.Code != http.StatusBadRequest {
		t.Fatalf("a new payload cannot use the retired parent: %d %s", fresh.Code, fresh.Body)
	}
}

func TestHandlePublicProposalRetryAfterVisitorNoteRedaction(t *testing.T) {
	srv := newTestAdminServer(t)
	body := `{"name":"redacted note bay","note":"fixture note","geometry":` + barePolygonA() + `,"submissionKey":"fixture-redaction-key"}`
	first := submitPublicProposal(t, srv, body)
	if first.Code != http.StatusOK {
		t.Fatalf("submit with a note: %d %s", first.Code, first.Body)
	}
	var receipt publicRegionProposalSubmissionResponse
	if err := json.Unmarshal(first.Body.Bytes(), &receipt); err != nil {
		t.Fatal(err)
	}
	events, err := srv.admin.ListHashRegionProposalEvents(receipt.ProposalID, 10, 0)
	if err != nil || len(events) != 1 || events[0].Kind != "submitted" {
		t.Fatalf("load initial submission event: %+v (%v)", events, err)
	}
	if err := srv.admin.RedactHashRegionProposalEvent(events[0].ProposalEventID, "fixture redaction", 0, "fixture admin"); err != nil {
		t.Fatal(err)
	}
	newBody := strings.Replace(body, "fixture note", "different note", 1)
	check := func() {
		t.Helper()
		original := submitPublicProposal(t, srv, body)
		altered := submitPublicProposal(t, srv, newBody)
		if original.Code != http.StatusConflict || altered.Code != http.StatusConflict || original.Body.String() != altered.Body.String() {
			t.Fatalf("redacted retries must receive the same neutral conflict: %d %s / %d %s", original.Code, original.Body, altered.Code, altered.Body)
		}
	}
	check()
	head, err := srv.admin.GetHashRegionProposal(receipt.ProposalID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := srv.admin.RejectHashRegionProposal(receipt.ProposalID, head.Revision, "fixture rejection", 0, "fixture admin"); err != nil {
		t.Fatal(err)
	}
	check()
	pending, err := srv.admin.ListPendingHashRegionProposals(10, 0)
	if err != nil || len(pending) != 0 {
		t.Fatalf("retries must not create pending proposals: %+v (%v)", pending, err)
	}
	rejected, err := srv.admin.ListHashRegionProposals("rejected", 10, 0)
	if err != nil || len(rejected) != 1 || rejected[0].ProposalID != receipt.ProposalID {
		t.Fatalf("retries must not create other threads: %+v (%v)", rejected, err)
	}
	events, err = srv.admin.ListHashRegionProposalEvents(receipt.ProposalID, 10, 0)
	if err != nil || len(events) != 3 {
		t.Fatalf("retries must not create events: %+v (%v)", events, err)
	}
	freshBody := strings.Replace(body, "fixture-redaction-key", "fresh-key", 1)
	if fresh := submitPublicProposal(t, srv, freshBody); fresh.Code != http.StatusOK {
		t.Fatalf("fresh token after rejection: %d %s", fresh.Code, fresh.Body)
	}
	if _, err := srv.admin.RecordPublicHashRegionProposal("#different bay", "", "fixture note", events[0].SnapshotGeometryJSON, "fixture-redaction-key"); err != nil {
		t.Fatalf("different identifiable payload with the same token: %v", err)
	}
}

func TestHandlePublicProposalSubmissionRejectsUnknownParent(t *testing.T) {
	srv := newTestAdminServer(t)
	store := srv.admin
	if err := store.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{
		{Name: "#coast"},
	}); err != nil {
		t.Fatalf("seed approved: %v", err)
	}
	payload := `{"name":"child bay","parentName":"#inland","geometry":` + barePolygonA() + `}`
	w := submitPublicProposal(t, srv, payload)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", w.Code, w.Body.String())
	}
	var rejected struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &rejected); err != nil {
		t.Fatalf("decode: %v body: %s", err, w.Body.String())
	}
	if !strings.Contains(rejected.Error, "not an approved") {
		t.Errorf("want approved-parent guidance, got %q", rejected.Error)
	}
}

func TestHandlePublicProposalSubmissionRejectsTakenName(t *testing.T) {
	srv := newTestAdminServer(t)
	payload := `{"name":"new bay","geometry":` + barePolygonA() + `}`
	first := submitPublicProposal(t, srv, payload)
	if first.Code != http.StatusOK {
		t.Fatalf("first submission: %d %s", first.Code, first.Body.String())
	}
	second := submitPublicProposal(t, srv,
		`{"name":"new bay","geometry":`+barePolygonB()+`,"submissionKey":"visitor-two"}`)
	if second.Code != http.StatusBadRequest {
		t.Fatalf("want 400, got %d: %s", second.Code, second.Body.String())
	}
	var rejected struct {
		Error string `json:"error"`
	}
	if err := json.Unmarshal(second.Body.Bytes(), &rejected); err != nil {
		t.Fatalf("decode: %v body: %s", err, second.Body.String())
	}
	if !strings.Contains(rejected.Error, "already used") {
		t.Errorf("want taken-name guidance, got %q", rejected.Error)
	}
	store := srv.admin
	pendingCount, countErr := store.CountPendingHashRegionProposals()
	if countErr != nil || pendingCount != 1 {
		t.Errorf("duplicate submission created a second thread: %v", countErr)
	}
}

func TestHandlePublicProposalSubmissionRejectsOversizeBody(t *testing.T) {
	srv := newTestAdminServer(t)
	junk := strings.Repeat("z", (1<<20)+256)
	payload := `{"name":"fat bay","properties":"` + junk + `","geometry":` + barePolygonA() + `}`
	w := submitPublicProposal(t, srv, payload)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("want 413, got %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "1 MiB") {
		t.Errorf("want 1 MiB cap guidance, got %q", w.Body.String())
	}
	store := srv.admin
	pendingCount, countErr := store.CountPendingHashRegionProposals()
	if countErr != nil || pendingCount != 0 {
		t.Errorf("oversize body recorded a thread: %v", countErr)
	}
}
