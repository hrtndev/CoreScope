package main

import (
	"fmt"
	"math"
	"net/http"
	"strings"
	"testing"
)

// PRO-1427 finding 10: anonymous admission control must run BEFORE expensive
// geometry parsing/validation, keyed on minimal short-lived data only.
// Pending capacity and caller-supplied idempotency keys are not temporal rate
// limits: a visitor (or script) that rotates submissionKey and names can hammer
// the full canonical Polygon validation without ever storing a row. These
// tests pin the specified limits through the registered public handler with
// real store readback; no visitor IP or fingerprint may persist in permanent
// proposal history.

func heavyMultiPolygon(memberCount, positionsPerRing int) string {
	members := make([]string, 0, memberCount)
	for m := 0; m < memberCount; m++ {
		// Each member is a distinct small square translated east/south so no
		// two members of one submission overlap or touch (canonical rule).
		offset := float64(m) * 2.0
		pts := make([]string, 0, positionsPerRing+1)
		for i := 0; i < positionsPerRing; i++ {
			angle := float64(i) * 2.0 * 3.141592653589793 / float64(positionsPerRing)
			radius := 0.25 + 0.15*math.Cos(13.0*angle)
			lon := offset + 0.5 + radius*math.Cos(angle)
			lat := -offset - 0.5 + radius*math.Sin(angle)
			pts = append(pts, fmt.Sprintf("[%.6f,%.6f]", lon, lat))
		}
		pts = append(pts, pts[0])
		ring := "[" + strings.Join(pts, ",") + "]"
		members = append(members, "["+ring+"]")
	}
	return "{\"type\":\"MultiPolygon\",\"coordinates\":[" + strings.Join(members, ",") + "]}"
}

func proposalPayload(name, geometry, key string) string {
	return `{"name":"` + name + `","geometry":` + geometry +
		`,"submissionKey":"` + key + `"}`
}

func TestPublicProposalRateLimitThrottlesDistinctAnonymousCandidates(t *testing.T) {
	srv := newTestAdminServer(t)
	heavy := heavyMultiPolygon(10, 800)

	var lastCode int
	var lastBody string
	for i := 0; i < 25; i++ {
		name := fmt.Sprintf("throttle %02d", i)
		key := fmt.Sprintf("throttle-key-%02d", i)
		w := submitPublicProposal(t, srv, proposalPayload(name, heavy, key))
		lastCode, lastBody = w.Code, w.Body.String()
		if lastCode == http.StatusTooManyRequests {
			pending, countErr := srv.admin.CountPendingHashRegionProposals()
			if countErr != nil || pending != int64(i) {
				t.Fatalf("throttled at %d with %d stored rows (err %v): rate limit must reject BEFORE storing", i, pending, countErr)
			}
			return
		}
		if lastCode != http.StatusOK {
			t.Fatalf("submission %d: want 200 or 429, got %d: %s", i, lastCode, lastBody)
		}
	}
	t.Fatalf("distinct-key anonymous burst never throttled within 25 heavy submissions; last response %d: %s", lastCode, lastBody)
}

func TestPublicProposalRateLimitDoesNotPersistVisitorIdentity(t *testing.T) {
	srv := newTestAdminServer(t)
	secret := "987654321-secret-visitor"
	w := submitPublicProposal(t, srv, proposalPayload("privacy bay", barePolygonA(), secret))
	if w.Code != http.StatusOK {
		t.Fatalf("want 200, got %d: %s", w.Code, w.Body.String())
	}
	queue, queueErr := srv.admin.ListPendingHashRegionProposals(10, 0)
	if queueErr != nil || len(queue) != 1 {
		t.Fatalf("pending queue after submission: %v", queueErr)
	}
	events, eventsErr := srv.admin.ListHashRegionProposalEvents(queue[0].ProposalID, 50, 0)
	if eventsErr != nil || len(events) == 0 {
		t.Fatalf("events for submitted thread: %v", eventsErr)
	}
	for _, event := range events {
		if strings.Contains(event.Note, secret) || strings.Contains(event.ActorLabel, secret) {
			t.Errorf("submitted-event note/actor must not persist the caller submission key: %q / %q", event.Note, event.ActorLabel)
		}
	}
}

func TestPublicProposalRateLimitKeepsEnforcingAtPendingCapacity(t *testing.T) {
	srv := newTestAdminServer(t)
	// This test isolates the capacity gate: the bounded reset hook stands in
	// for window expiry between admission-budget groups, so the only refusal
	// path under test stays pending capacity itself.
	srv.resetPublicProposalAdmission()
	const pendingCap = 200
	for i := 0; i < pendingCap; i++ {
		// "cap" would normalize to "#cap"; keep every name distinct after the
		// '#' prefix or the canonical duplicate-name check fires first.
		name := fmt.Sprintf("capacity %03d", i)
		key := fmt.Sprintf("cap-key-%03d", i)
		if i%publicProposalAdmissionMaxSource == 0 {
			srv.resetPublicProposalAdmission()
		}
		w := submitPublicProposal(t, srv, proposalPayload(name, barePolygonA(), key))
		if w.Code != http.StatusOK {
			t.Fatalf("fill submission %d: want 200, got %d: %s", i, w.Code, w.Body.String())
		}
	}
	pending, countErr := srv.admin.CountPendingHashRegionProposals()
	if countErr != nil || pending != pendingCap {
		t.Fatalf("queue must sit at exactly the cap, got %d (err %v)", pending, countErr)
	}
	// A fresh candidate identity beyond capacity must still be refused —
	// capacity protection keeps working when admission would otherwise pass.
	// Admission is reset first so the refusal can only come from capacity.
	srv.resetPublicProposalAdmission()
	w := submitPublicProposal(t, srv, proposalPayload("beyond cap", barePolygonA(), "cap-key-fresh"))
	if w.Code != http.StatusTooManyRequests {
		t.Errorf("at-capacity submission with a fresh key: want 429, got %d: %s", w.Code, w.Body.String())
	}
	pendingAfter, afterErr := srv.admin.CountPendingHashRegionProposals()
	if afterErr != nil || pendingAfter != pendingCap {
		t.Errorf("refused at-capacity submissions must not grow the queue: %d (err %v)", pendingAfter, afterErr)
	}
}

func TestPublicProposalRateLimitExpiresAndAllowsMore(t *testing.T) {
	srv := newTestAdminServer(t)
	// Exhaust one source's short-lived budget with distinct names/keys.
	for i := 0; i < 6; i++ {
		w := submitPublicProposal(t, srv,
			proposalPayload(fmt.Sprintf("expiry %d", i), barePolygonA(), fmt.Sprintf("expiry-key-%d", i)))
		if w.Code != http.StatusOK {
			t.Fatalf("fill %d: want 200, got %d: %s", i, w.Code, w.Body.String())
		}
	}
	throttled := submitPublicProposal(t, srv, proposalPayload("expiry locked", barePolygonA(), "expiry-key-lock"))
	if throttled.Code != http.StatusTooManyRequests {
		t.Fatalf("within-window saturated source: want 429, got %d: %s", throttled.Code, throttled.Body.String())
	}
	// The bounded reset hook stands in for window expiry: the same coarse
	// source must be admitted again once the short-lived state is gone.
	srv.resetPublicProposalAdmission()
	after := submitPublicProposal(t, srv, proposalPayload("after expiry", barePolygonA(), "expiry-key-after"))
	if after.Code != http.StatusOK {
		t.Fatalf("after admission-window expiry want 200, got %d: %s", after.Code, after.Body.String())
	}
}

func TestPublicProposalRateLimitDoesNotThrottleRejectedNameResubmission(t *testing.T) {
	srv := newTestAdminServer(t)
	first := submitPublicProposal(t, srv, proposalPayload("recycled bay", barePolygonA(), "recycle-key-1"))
	if first.Code != http.StatusOK {
		t.Fatalf("first submission: want 200, got %d: %s", first.Code, first.Body.String())
	}
	queue, queueErr := srv.admin.ListPendingHashRegionProposals(10, 0)
	if queueErr != nil || len(queue) != 1 {
		t.Fatalf("pending queue after first submission: %v", queueErr)
	}
	other := submitPublicProposal(t, srv, proposalPayload("other bay", barePolygonA(), "recycle-key-2"))
	if other.Code != http.StatusOK {
		t.Fatalf("second submission: want 200, got %d: %s", other.Code, other.Body.String())
	}
	if _, rejectErr := srv.admin.RejectHashRegionProposal(
		queue[0].ProposalID, queue[0].Revision, "parked", 1, "admin"); rejectErr != nil {
		t.Fatalf("reject first thread: %v", rejectErr)
	}
	// Product rule 1: a rejected name may be proposed again. Admission is
	// reset first (window expiry) so the only thing that could refuse this
	// legitimate resubmission is a limiter that wrongly locks rejected names.
	srv.resetPublicProposalAdmission()
	resubmit := submitPublicProposal(t, srv, proposalPayload("recycled bay", barePolygonA(), "recycle-key-3"))
	if resubmit.Code != http.StatusOK {
		t.Errorf("resubmitting a rejected name within the admission window: want 200, got %d: %s",
			resubmit.Code, resubmit.Body.String())
	}
	pending, countErr := srv.admin.CountPendingHashRegionProposals()
	if countErr != nil || pending != 2 {
		t.Errorf("want 2 pending threads after resubmission, got %d (err %v)", pending, countErr)
	}
}
