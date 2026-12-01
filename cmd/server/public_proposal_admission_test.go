package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func publicProposalAdmissionRequest(peer, forwardedFor string) *http.Request {
	r := httptest.NewRequest(http.MethodPost, "/", nil)
	r.RemoteAddr = peer
	r.Header.Set("User-Agent", "Mozilla synthetic browser")
	if forwardedFor != "" {
		r.Header.Set("X-Forwarded-For", forwardedFor)
	}
	return r
}

func TestPublicProposalAdmissionSeparatesTrustedProxyClients(t *testing.T) {
	for _, tc := range []struct {
		name, peer, first, sameClass, distinctClass, coarseKey string
		trusted                                                []string
	}{
		{"default Caddy IPv4 loopback", "127.0.0.1:42000", "198.51.100.20", "198.51.100.21", "203.0.113.21", "198.51.96.0|browser", nil},
		{"default Caddy IPv6 loopback", "[::1]:42000", "2001:db8:1::20", "2001:db8:2::21", "203.0.113.21", "2001:da0::|browser", nil},
		{"configured proxy chain", "10.0.0.3:42000", "192.0.2.10, 198.51.100.20, 10.0.0.2", "203.0.113.10, 198.51.100.21, 10.0.0.2", "192.0.2.11, 203.0.113.21, 10.0.0.2", "198.51.96.0|browser", []string{"10.0.0.0/24"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := &Config{WebSocket: &WebSocketConfig{TrustedProxyCIDRs: tc.trusted}}
			hub := newHubWithLimits(cfg.WebSocketMaxClients(), cfg.WebSocketMaxClientsPerIP())
			hub.SetTrustedProxyCIDRs(cfg.WebSocketTrustedProxyCIDRs())
			srv := NewServer(nil, cfg, hub)
			for i := 0; i < 6; i++ {
				if !srv.publicProposalAdmit(publicProposalAdmissionRequest(tc.peer, tc.first)) {
					t.Fatalf("refused request %d before the six-request budget was spent", i+1)
				}
			}
			if srv.publicProposalAdmit(publicProposalAdmissionRequest(tc.peer, tc.sameClass)) {
				t.Error("another address in the same coarse class bypassed the budget")
			}
			if !srv.publicProposalAdmit(publicProposalAdmissionRequest(tc.peer, tc.distinctClass)) {
				t.Error("a distinct coarse class was throttled with the first class")
			}
			entries := srv.publicProposalAdmission.entries
			if len(entries) != 2 || entries[tc.coarseKey].count != 6 || entries["203.0.112.0|browser"].count != 1 {
				t.Error("admission state did not contain only the expected coarse network and browser buckets")
			}
		})
	}
}

func TestPublicProposalAdmissionFallsBackToPeer(t *testing.T) {
	for _, tc := range []struct {
		name, peer, forwardedFor string
		withHub                  bool
	}{
		{"direct non-loopback ignores forwarding", "192.0.2.10:42000", "203.0.113.21", true},
		{"no trust policy ignores forwarding", "127.0.0.1:42000", "203.0.113.21", false},
		{"malformed chain ignores forwarding", "127.0.0.1:42000", "invalid, 203.0.113.21", true},
		{"missing chain ignores other forwarding headers", "[::1]:42000", "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var hub *Hub
			if tc.withHub {
				hub = newHubWithLimits(defaultWebSocketMaxClients, defaultWebSocketMaxClientsPerIP)
			}
			srv := NewServer(nil, nil, hub)
			for i := 0; i < 6; i++ {
				if !srv.publicProposalAdmit(publicProposalAdmissionRequest(tc.peer, "")) {
					t.Fatalf("refused peer request %d before the budget was spent", i+1)
				}
			}
			r := publicProposalAdmissionRequest(tc.peer, tc.forwardedFor)
			r.Header.Set("X-Real-IP", "203.0.113.21")
			r.Header.Set("Forwarded", "for=203.0.113.21")
			if srv.publicProposalAdmit(r) || len(srv.publicProposalAdmission.entries) != 1 {
				t.Error("unverified forwarding changed the exhausted peer's admission bucket")
			}
		})
	}
}

func TestPublicProposalAdmissionRetainsBoundedWindow(t *testing.T) {
	srv := &Server{}
	const maxClasses = 1024
	for i := 0; i < maxClasses; i++ {
		peer := fmt.Sprintf("10.%d.%d.1:42000", i/16, (i%16)*16)
		if !srv.publicProposalAdmit(publicProposalAdmissionRequest(peer, "")) {
			t.Fatalf("refused class %d before the class table reached its cap", i+1)
		}
	}
	fresh := publicProposalAdmissionRequest("192.0.2.10:42000", "")
	if srv.publicProposalAdmit(fresh) || len(srv.publicProposalAdmission.entries) != maxClasses {
		t.Fatal("a new class bypassed the cap while all classes were unexpired")
	}
	const oldestKey = "10.0.0.0|browser"
	entry := srv.publicProposalAdmission.entries[oldestKey]
	entry.firstSeen = time.Now().Add(-5 * time.Minute)
	srv.publicProposalAdmission.entries[oldestKey] = entry
	if !srv.publicProposalAdmit(fresh) || len(srv.publicProposalAdmission.entries) != maxClasses {
		t.Fatal("a new class was not admitted in place of the expired slot after five minutes")
	}
	if _, found := srv.publicProposalAdmission.entries[oldestKey]; found {
		t.Error("admission did not reclaim the expired class")
	}
}
