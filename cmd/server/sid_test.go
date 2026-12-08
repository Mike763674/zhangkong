package main

import (
	"strings"
	"testing"

	"palmdesk/internal/proto"
)

// The server takes a session's id as the PC does (internal/host's
// validSid): the ids phones and the tools make, nothing a log line could
// be forged with.
func TestValidSid(t *testing.T) {
	for _, s := range []string{
		"p0123456789abcdef01234567", // a phone's: "p" and 24 hex digits
		"t0000000000000a",           // phonetest's
		"s0123456789abcdef",         // sigtest's
		"a-b_c-d_",
		"ABCDEFGH",
		strings.Repeat("p", 64),
	} {
		if !validSid(s) {
			t.Errorf("%q refused as a session id", s)
		}
	}
	for _, s := range []string{
		"", "p123456", strings.Repeat("p", 65),
		"p0123456\n2024/12/07 forged", "p0123456 789", "p01234567é", "p0123456\x00", "p0123456:789", "p0123456/789", "p0123456.789",
	} {
		if validSid(s) {
			t.Errorf("%q taken as a session id", s)
		}
	}
}

// A connect with an id the PC would not take is answered with
// "bad-message" (the id sent back, unless it is too long), and nothing
// reaches the PC or is kept.
func TestConnectWithBadSid(t *testing.T) {
	h := testHub(false)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	for _, c := range []struct{ sid, back string }{
		{"p0123456\n2024/12/07 12:00:00 forged line", "p0123456\n2024/12/07 12:00:00 forged line"},
		{"short", "short"},
		{"", ""},
		{strings.Repeat("p", 65), ""},
		{strings.Repeat("<", 4096), ""},
	} {
		h.dispatch(phone, msg(proto.TConnect, c.sid, proto.Connect{HostID: hostA}))
		m := next(t, phone)
		if m.T != proto.TError || m.Err != "bad-message" || m.Sid != c.back {
			t.Errorf("sid %.20q: phone got %s %q (sid %.20q), want error bad-message (sid %.20q)", c.sid, m.T, m.Err, m.Sid, c.back)
		}
		none(t, host)
		if len(h.sessions) != 0 {
			t.Fatalf("sid %.20q: %d sessions kept", c.sid, len(h.sessions))
		}
	}
	// One the PC takes goes on to it as before.
	const sid = "p0123456789abcdef01234567"
	h.dispatch(phone, msg(proto.TConnect, sid, proto.Connect{HostID: hostA}))
	if m := next(t, host); m.T != proto.TConnect || m.Sid != sid {
		t.Fatalf("host got %s %s, want connect %s", m.T, m.Sid, sid)
	}
	none(t, phone)
	if h.sessions[sid] == nil {
		t.Error("no session kept for a good id")
	}
}
