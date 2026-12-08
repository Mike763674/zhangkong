package main

import (
	"strings"
	"testing"

	"palmdesk/internal/proto"
)

// A server without a host allow list hands out STUN alone: the failure
// says how a test server of one's own gives out TURN; one that offers TURN
// over TCP alone says why there is none over UDP; with TURN there is no
// hint.
func TestNoRelayHint(t *testing.T) {
	stun := proto.ICEServer{URLs: []string{"stun:stun.example.test:3478"}}
	tcp := proto.ICEServer{URLs: []string{"turn:203.0.113.1:3478?transport=tcp"}, Username: "1:abc", Credential: "pw"}
	both := proto.ICEServer{URLs: []string{"turn:203.0.113.1:3478?transport=udp", "turn:203.0.113.1:3478?transport=tcp"}, Username: "1:abc", Credential: "pw"}

	for _, ice := range [][]proto.ICEServer{nil, {stun}} {
		h := noRelayHint(ice, "tcp")
		if !strings.Contains(h, "-open") || !strings.Contains(h, "hosts file") || !strings.Contains(h, "-dir") {
			t.Errorf("STUN only (%d servers): %q", len(ice), h)
		}
	}
	if h := noRelayHint([]proto.ICEServer{tcp, stun}, "udp"); !strings.Contains(h, "-udp-public") || strings.Contains(h, "-open") {
		t.Errorf("TURN over TCP only, asked for UDP: %q", h)
	}
	for _, c := range []struct {
		ice       []proto.ICEServer
		transport string
	}{{[]proto.ICEServer{tcp, stun}, "tcp"}, {[]proto.ICEServer{both, stun}, "udp"}, {[]proto.ICEServer{both}, "tcp"}} {
		if h := noRelayHint(c.ice, c.transport); h != "" {
			t.Errorf("TURN over %s is there: %q", c.transport, h)
		}
	}
	if server, user, pass := turnServer([]proto.ICEServer{stun, both}, "udp"); server != "203.0.113.1:3478" || user != "1:abc" || pass != "pw" {
		t.Errorf("turnServer: %q %q %q", server, user, pass)
	}
	if server, _, _ := turnServer([]proto.ICEServer{stun}, "tcp"); server != "" {
		t.Errorf("turnServer of STUN alone: %q", server)
	}
}
