package main

import (
	"fmt"
	"net/http"
	"reflect"
	"testing"
)

func TestRegisteredEventRedactionRequiresCurrentThread(t *testing.T) {
	j := newProposalJourney(t)
	j.seedAdmin("moderator")
	j.login("moderator")
	a, err := j.admin.RecordHashRegionProposal("#scope-a", "", "note a", barePolygonA(), "scope-a")
	if err != nil {
		t.Fatal(err)
	}
	b, err := j.admin.RecordHashRegionProposal("#scope-b", "", "note b", barePolygonA(), "scope-b")
	if err != nil {
		t.Fatal(err)
	}
	eventsA, err := j.admin.ListHashRegionProposalEvents(a.ProposalID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	eventsB, err := j.admin.ListHashRegionProposalEvents(b.ProposalID, 20, 0)
	if err != nil {
		t.Fatal(err)
	}
	eventID := eventsB[0].ProposalEventID
	path := "/api/admin/proposals/hash-regions/redact-event"
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{"wrong thread", fmt.Sprintf(`{"proposalId":%d,"expectedRevision":1,"eventId":%d,"reason":"test"}`, a.ProposalID, eventID), http.StatusConflict},
		{"stale", fmt.Sprintf(`{"proposalId":%d,"expectedRevision":2,"eventId":%d,"reason":"test"}`, b.ProposalID, eventID), http.StatusConflict},
		{"missing thread", fmt.Sprintf(`{"expectedRevision":1,"eventId":%d,"reason":"test"}`, eventID), http.StatusBadRequest},
		{"missing revision", fmt.Sprintf(`{"proposalId":%d,"eventId":%d,"reason":"test"}`, b.ProposalID, eventID), http.StatusBadRequest},
		{"missing proposal", fmt.Sprintf(`{"proposalId":999999,"expectedRevision":1,"eventId":%d,"reason":"test"}`, eventID), http.StatusNotFound},
		{"missing event id", fmt.Sprintf(`{"proposalId":%d,"expectedRevision":1,"reason":"test"}`, b.ProposalID), http.StatusBadRequest},
		{"absent event", fmt.Sprintf(`{"proposalId":%d,"expectedRevision":1,"eventId":999999,"reason":"test"}`, b.ProposalID), http.StatusConflict},
	} {
		t.Run(tc.name, func(t *testing.T) {
			status, body := j.visit(http.MethodPost, path, tc.body, true)
			if status != tc.status {
				t.Errorf("status=%d want=%d body=%s", status, tc.status, body)
			}
			headA, _ := j.admin.GetHashRegionProposal(a.ProposalID)
			headB, _ := j.admin.GetHashRegionProposal(b.ProposalID)
			afterA, _ := j.admin.ListHashRegionProposalEvents(a.ProposalID, 20, 0)
			afterB, _ := j.admin.ListHashRegionProposalEvents(b.ProposalID, 20, 0)
			if !reflect.DeepEqual(headA, a) || !reflect.DeepEqual(headB, b) || !reflect.DeepEqual(afterA, eventsA) || !reflect.DeepEqual(afterB, eventsB) {
				t.Fatal("refused request changed a thread or history")
			}
		})
	}
	status, body := j.visit(http.MethodPost, path, fmt.Sprintf(`{"proposalId":%d,"expectedRevision":1,"eventId":%d,"reason":"test"}`, b.ProposalID, eventID), true)
	if status != http.StatusOK {
		t.Fatalf("valid status=%d body=%s", status, body)
	}
	after, err := j.admin.ListHashRegionProposalEvents(b.ProposalID, 20, 0)
	if err != nil || len(after) != 2 || !after[0].Redacted || after[1].RedactionTargetID != eventID {
		t.Fatalf("valid redaction history: %+v %v", after, err)
	}
}
