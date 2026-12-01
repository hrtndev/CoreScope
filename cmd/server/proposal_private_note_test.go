package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gorilla/mux"
	"github.com/meshcore-analyzer/admindb"
)

func TestRegisteredApprovalKeepsProposalNotePrivate(t *testing.T) {
	srv := newTestAdminServer(t)
	if err := srv.admin.ReplaceHashRegionDefinitions([]admindb.HashRegionDefinition{{Name: "#coast"}}); err != nil {
		t.Fatal(err)
	}
	const note = "private boundary source"
	proposal, err := srv.admin.RecordHashRegionProposal("new bay", "#coast", note, barePolygonA(), "private-note-test")
	if err != nil {
		t.Fatal(err)
	}
	session, csrf := logModeratorIn(t, srv)
	srv.cfg = &Config{}
	srv.perfStats = &PerfStats{Endpoints: make(map[string]*EndpointPerf)}
	router := mux.NewRouter()
	srv.RegisterRoutes(router)
	visit := func(method, path, body string, authenticated bool) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		if authenticated {
			req.AddCookie(session)
			if method != http.MethodGet {
				req.AddCookie(csrf)
				req.Header.Set(adminCSRFHeaderName, csrf.Value)
			}
		}
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		return w
	}
	historyPath := fmt.Sprintf("/api/admin/proposals/hash-regions/%d", proposal.ProposalID)
	if w := visit(http.MethodGet, historyPath, "", false); w.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous history status = %d", w.Code)
	}
	checkHistory := func() {
		t.Helper()
		w := visit(http.MethodGet, historyPath, "", true)
		if w.Code != http.StatusOK {
			t.Fatalf("history: %d %s", w.Code, w.Body.String())
		}
		var page adminProposalHistoryPage
		if err := json.Unmarshal(w.Body.Bytes(), &page); err != nil {
			t.Fatal(err)
		}
		for _, event := range page.Events {
			if event.Kind == "submitted" && event.Note == note {
				return
			}
		}
		t.Fatalf("submitted private note missing from history: %+v", page.Events)
	}
	checkHistory()
	w := visit(http.MethodPost, "/api/admin/proposals/hash-regions/approve", decisionPayload(proposal.ProposalID, proposal.Revision), true)
	if w.Code != http.StatusOK {
		t.Fatalf("approve: %d %s", w.Code, w.Body.String())
	}
	stored := approvedDefinitionNames(t, srv)["#new bay"]
	if stored.Name != "#new bay" || stored.ParentName != "#coast" || stored.GeometryJSON != proposal.GeometryJSON || stored.Description != "" {
		t.Fatalf("published definition must exclude private note: %+v", stored)
	}
	checkHistory()
	w = visit(http.MethodGet, "/api/admin/hash-regions", "", true)
	if w.Code != http.StatusOK {
		t.Fatalf("editor read: %d %s", w.Code, w.Body.String())
	}
	var snapshot editorSnapshot
	if err := json.Unmarshal(w.Body.Bytes(), &snapshot); err != nil {
		t.Fatal(err)
	}
	found := false
	for i := range snapshot.HashRegionDefinitions {
		if snapshot.HashRegionDefinitions[i].Name == "#new bay" {
			found = true
			if snapshot.HashRegionDefinitions[i].Description != "" {
				t.Fatal("editor exposed private note as public description")
			}
			snapshot.HashRegionDefinitions[i].Description = "explicit public description"
		}
	}
	if !found {
		t.Fatal("approved region missing from editor")
	}
	body, err := json.Marshal(snapshot)
	if err != nil {
		t.Fatal(err)
	}
	w = visit(http.MethodPut, "/api/admin/hash-regions", string(body), true)
	if w.Code != http.StatusOK {
		t.Fatalf("editor save: %d %s", w.Code, w.Body.String())
	}
	stored = approvedDefinitionNames(t, srv)["#new bay"]
	if stored.Description != "explicit public description" || stored.GeometryJSON != proposal.GeometryJSON || stored.ParentName != "#coast" {
		t.Fatalf("explicit public description not saved independently: %+v", stored)
	}
	checkHistory()
}
