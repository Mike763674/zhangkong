package main

import (
	"encoding/json"
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/pion/turn/v5"

	"palmdesk/internal/proto"
)

const (
	hostA  = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	hostB  = "dddddddddddddddddddddddddddddddd"
	phoneA = "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	phoneB = "cccccccccccccccccccccccccccccccc"
)

func testHub(open bool, allow ...string) *hub {
	list := map[string]bool{}
	for _, id := range allow {
		list[id] = true
	}
	return newHub(make([]byte, 32), "203.0.113.1", "3478", []string{"stun:stun.example.test:3478"}, false, list, open)
}

// joined brings in a client as serveWS does after its handshake, and takes
// its welcome.
func joined(t *testing.T, h *hub, id, role string) *client {
	t.Helper()
	c := newClient(id, role, role+"-"+id[:4], "pub-"+id, "198.51.100.7")
	h.join(c)
	if m := next(t, c); m.T != proto.TWelcome {
		t.Fatalf("%s %s: first message %q, want welcome", role, id, m.T)
	}
	return c
}

// next takes the next message queued for c, as its connection's writer does.
func next(t *testing.T, c *client) proto.Msg {
	t.Helper()
	select {
	case m := <-c.out:
		c.sent(m)
		return m
	default:
		t.Fatalf("%s %s: no message", c.role, c.id)
		return proto.Msg{}
	}
}

// drain takes every message queued for c, and counts them.
func drain(c *client) int {
	n := 0
	for len(c.out) > 0 {
		c.sent(<-c.out)
		n++
	}
	return n
}

// none checks that nothing is queued for c.
func none(t *testing.T, c *client) {
	t.Helper()
	select {
	case m := <-c.out:
		t.Fatalf("%s %s: unexpected %s (%s)", c.role, c.id, m.T, m.Err)
	default:
	}
}

func msg(typ, sid string, d any) proto.Msg {
	m := proto.New(typ, d)
	m.Sid = sid
	return m
}

func turnUser(ice []proto.ICEServer) string {
	for _, s := range ice {
		for _, u := range s.URLs {
			if strings.HasPrefix(u, "turn:") {
				return s.Username
			}
		}
	}
	return ""
}

func turnOK(h *hub, user string) bool {
	_, _, ok := h.turnAuth(&turn.RequestAttributes{Username: user, Realm: realm})
	return ok
}

func welcomeICE(t *testing.T, h *hub, id, role string) []proto.ICEServer {
	t.Helper()
	c := newClient(id, role, "x", "pub-"+id, "198.51.100.7")
	h.join(c)
	m := next(t, c)
	var w proto.Welcome
	if m.T != proto.TWelcome || m.Decode(&w) != nil {
		t.Fatalf("first message %q, want welcome", m.T)
	}
	h.unregister(c)
	return w.ICE
}

// accepted has phone open session sid with host, and the host accept it;
// it returns the phone's TURN username ("" without one).
func accepted(t *testing.T, h *hub, phone, host *client, sid string) string {
	t.Helper()
	h.dispatch(phone, msg(proto.TConnect, sid, proto.Connect{HostID: host.id, Opts: json.RawMessage(`{"w":1080,"h":2400}`)}))
	if m := next(t, host); m.T != proto.TConnect || m.Sid != sid {
		t.Fatalf("host got %s %s, want connect %s", m.T, m.Sid, sid)
	}
	h.dispatch(host, proto.Msg{T: proto.TAccept, Sid: sid})
	m := next(t, phone)
	var a proto.Accept
	if m.T != proto.TAccept || m.Decode(&a) != nil {
		t.Fatalf("phone got %s, want accept", m.T)
	}
	return turnUser(a.ICE)
}

func TestRelayOnlyWithAllowList(t *testing.T) {
	// Without an allow list: hosts register, but nobody gets TURN.
	h := testHub(false)
	if u := turnUser(welcomeICE(t, h, hostA, proto.RoleHost)); u != "" {
		t.Fatalf("host got TURN credentials without an allow list: %s", u)
	}
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	if u := accepted(t, h, phone, host, "s-open-1"); u != "" {
		t.Fatalf("phone got TURN credentials without an allow list: %s", u)
	}
	// Nor do credentials handed out earlier, by a server that did, work.
	old := testHub(true)
	hostUser := turnUser(old.iceFor(hostA, ""))
	if hostUser == "" || !turnOK(old, hostUser) {
		t.Fatalf("-open: host credentials %q refused", hostUser)
	}
	if turnOK(h, hostUser) || turnOK(h, turnUser(old.iceFor(phoneA, "s-open-1"))) {
		t.Fatal("credentials accepted without an allow list")
	}

	// With an allow list: hosts on it, and only they.
	h = testHub(false, hostA)
	user := turnUser(welcomeICE(t, h, hostA, proto.RoleHost))
	if user == "" || !turnOK(h, user) {
		t.Fatalf("listed host: credentials %q missing or refused", user)
	}
	if turnOK(h, turnUser(old.iceFor(hostB, ""))) {
		t.Fatal("credentials of a host not on the list accepted")
	}
	if turnOK(h, fmt.Sprintf("%d:%s", time.Now().Add(-time.Minute).Unix(), hostA)) {
		t.Fatal("expired credentials accepted")
	}
}

func TestWelcomeFirst(t *testing.T) {
	h := testHub(false, hostA)
	later := due(h)
	// A pairing's last word waiting for the phone's next connection goes
	// out after the welcome, never before it.
	word := proto.New(proto.TPaired, proto.Paired{HostID: hostA})
	h.pending[pairKey(hostA, phoneA)] = &pairing{until: time.Now().Add(time.Minute), confirmed: true, last: &word}
	p := newClient(phoneA, proto.RolePhone, "phone", "pub", "198.51.100.7")
	h.join(p)
	runDue(t, later, 1)
	if m := next(t, p); m.T != proto.TWelcome {
		t.Fatalf("first message %q, want welcome", m.T)
	}
	if m := next(t, p); m.T != proto.TPaired {
		t.Fatalf("second message %q, want paired", m.T)
	}
	none(t, p)
}

func TestSessionOutlivesConnections(t *testing.T) {
	h := testHub(false, hostA)
	host, p1 := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-protocol-7"
	user := accepted(t, h, p1, host, sid)
	if !turnOK(h, user) {
		t.Fatal("phone credentials refused during the session")
	}

	// The phone's connection goes: the PC hears of it, the session stays,
	// and so do the phone's TURN credentials.
	h.unregister(p1)
	if m := next(t, host); m.T != proto.TBye || m.Err != "peer-gone" || m.Sid != sid {
		t.Fatalf("host got %s %q, want bye peer-gone", m.T, m.Err)
	}
	s := h.sessions[sid]
	if s == nil || s.phone != nil || s.phoneAway.IsZero() {
		t.Fatalf("session after the phone left: %+v", s)
	}
	if !turnOK(h, user) {
		t.Fatal("phone credentials refused while its connection is away")
	}
	h.dispatch(host, msg(proto.TSignal, sid, proto.Signal{Kind: "candidate", Payload: "x"}))

	// It comes back: the session is its again.
	p2 := joined(t, h, phoneA, proto.RolePhone)
	if s.phone != p2 || !s.phoneAway.IsZero() {
		t.Fatalf("session after the phone came back: %+v", s)
	}
	h.dispatch(host, msg(proto.TSignal, sid, proto.Signal{Kind: "candidate", Payload: "y"}))
	if m := next(t, p2); m.T != proto.TSignal || m.From != hostA {
		t.Fatalf("phone got %s, want the PC's signal", m.T)
	}

	// The PC's connection goes and comes back.
	h.unregister(host)
	if m := next(t, p2); m.T != proto.TBye || m.Err != "peer-gone" {
		t.Fatalf("phone got %s %q, want bye peer-gone", m.T, m.Err)
	}
	if !turnOK(h, user) {
		t.Fatal("phone credentials refused while the PC's connection is away")
	}
	host2 := joined(t, h, hostA, proto.RoleHost)
	if s.host != host2 || !s.hostAway.IsZero() {
		t.Fatal("session not back with the PC's new connection")
	}

	// The session ends: its credentials end with it.
	h.dispatch(host2, proto.Msg{T: proto.TBye, Sid: sid, Err: "ended on PC"})
	if m := next(t, p2); m.T != proto.TBye || m.Err != "ended on PC" {
		t.Fatalf("phone got %s %q, want the PC's bye", m.T, m.Err)
	}
	if h.sessions[sid] != nil || turnOK(h, user) {
		t.Fatal("session or credentials outlived its bye")
	}
}

func TestReattachOnMessage(t *testing.T) {
	h := testHub(false, hostA)
	host, p1 := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-reattach"
	accepted(t, h, p1, host, sid)
	p2 := joined(t, h, phoneA, proto.RolePhone) // the newest connection takes the session
	if h.sessions[sid].phone != p2 {
		t.Fatal("session not with the phone's newest connection")
	}
	// A message on the other connection shows that one is in use.
	h.dispatch(p1, msg(proto.TSignal, sid, proto.Signal{Kind: "candidate", Payload: "z"}))
	next(t, host)
	if h.sessions[sid].phone != p1 {
		t.Fatal("session not with the connection the phone used")
	}
	// Another phone cannot take it.
	other := joined(t, h, phoneB, proto.RolePhone)
	h.dispatch(other, msg(proto.TSignal, sid, proto.Signal{Kind: "candidate", Payload: "w"}))
	none(t, host)
	if h.sessions[sid].phone != p1 {
		t.Fatal("a stranger took the session")
	}
	// Nor can the phone accept or reject for the PC.
	h.dispatch(p1, proto.Msg{T: proto.TReject, Sid: sid})
	none(t, host)
	if h.sessions[sid] == nil {
		t.Fatal("the phone's reject ended the session")
	}
	// When a connection of the phone goes, another one takes over quietly.
	h.unregister(p1)
	none(t, host)
	if h.sessions[sid].phone != p2 {
		t.Fatal("session not handed to the phone's other connection")
	}
}

func TestPCReconnectIsQuiet(t *testing.T) {
	h := testHub(false, hostA)
	host1, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-pc-reconnect"
	accepted(t, h, phone, host1, sid)
	host2 := joined(t, h, hostA, proto.RoleHost)
	select {
	case <-host1.done:
	default:
		t.Fatal("the PC's old connection was not closed")
	}
	if h.sessions[sid].host != host2 {
		t.Fatal("session not with the PC's new connection")
	}
	// The old connection's end, noticed later, is no news to the phone.
	h.unregister(host1)
	none(t, phone)
	if h.hosts[hostA] != host2 || h.sessions[sid].host != host2 {
		t.Fatal("the old connection's end undid the new one")
	}
}

func TestConnectNotAcceptedGoesWithPhone(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-not-accepted"
	h.dispatch(phone, msg(proto.TConnect, sid, proto.Connect{HostID: hostA}))
	next(t, host)
	if turnOK(h, turnUser(h.iceFor(phoneA, sid))) {
		t.Fatal("credentials for a session the PC has not accepted")
	}
	h.unregister(phone)
	if m := next(t, host); m.T != proto.TBye || m.Err != "peer-gone" {
		t.Fatalf("host got %s %q, want bye peer-gone", m.T, m.Err)
	}
	if h.sessions[sid] != nil {
		t.Fatal("a session the PC never accepted outlived the phone's connection")
	}
}

func TestConnectNotAcceptedGoesWithPC(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-pc-left-early"
	h.dispatch(phone, msg(proto.TConnect, sid, proto.Connect{HostID: hostA}))
	next(t, host)
	h.unregister(host)
	if m := next(t, phone); m.T != proto.TBye || m.Err != "peer-gone" || m.Sid != sid {
		t.Fatalf("phone got %s %q, want bye peer-gone", m.T, m.Err)
	}
	if h.sessions[sid] != nil {
		t.Fatal("a session the PC never accepted outlived the PC's connection")
	}
	// Its new connection is not given the old connect's session.
	host2 := joined(t, h, hostA, proto.RoleHost)
	h.dispatch(host2, proto.Msg{T: proto.TAccept, Sid: sid})
	none(t, phone)
}

func TestOldPhoneByeEndsSessionWhilePCAway(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-old-phone"
	user := accepted(t, h, phone, host, sid)
	h.unregister(host)
	next(t, phone) // bye peer-gone
	// An app that gives the session up on that says bye, and the server
	// forgets the session at once, as it did before.
	h.dispatch(phone, proto.Msg{T: proto.TBye, Sid: sid})
	if h.sessions[sid] != nil || turnOK(h, user) {
		t.Fatal("session or credentials outlived the phone's bye")
	}
	host2 := joined(t, h, hostA, proto.RoleHost)
	none(t, host2)
}

func TestAwayIsPerSide(t *testing.T) {
	h := testHub(false, hostA)
	host, p1 := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-away-sides"
	accepted(t, h, p1, host, sid)
	h.unregister(p1)
	h.unregister(host)
	s := h.sessions[sid]
	// The PC left a minute later than the phone; the phone comes back.
	s.phoneAway = s.phoneAway.Add(-time.Minute)
	hostLeft := s.hostAway
	joined(t, h, phoneA, proto.RolePhone)
	if !s.phoneAway.IsZero() || !s.hostAway.Equal(hostLeft) {
		t.Fatalf("away since: phone %v, PC %v", s.phoneAway, s.hostAway)
	}
	h.sweep(hostLeft.Add(sessionAwayFor - time.Second))
	if h.sessions[sid] == nil {
		t.Fatal("session forgotten before the PC had been away long enough")
	}
	h.sweep(hostLeft.Add(sessionAwayFor + time.Second))
	if h.sessions[sid] != nil {
		t.Fatal("session kept after the PC had been away too long")
	}
}

func TestClosedConnectionDoesNotTakeSession(t *testing.T) {
	h := testHub(false, hostA)
	host1, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-closed"
	accepted(t, h, phone, host1, sid)
	host2 := joined(t, h, hostA, proto.RoleHost) // closes host1
	// What the old connection still sends is passed on, but the session
	// stays with the new one.
	h.dispatch(host1, msg(proto.TSignal, sid, proto.Signal{Kind: "candidate", Payload: "late"}))
	if m := next(t, phone); m.T != proto.TSignal {
		t.Fatalf("phone got %s, want the signal", m.T)
	}
	if s := h.sessions[sid]; s.host != host2 {
		t.Fatal("a closed connection took the session")
	}
	// Likewise the phone's: a connection on its way out does not inherit.
	p2 := joined(t, h, phoneA, proto.RolePhone)
	p2.close()
	h.dispatch(phone, msg(proto.TSignal, sid, proto.Signal{Kind: "candidate", Payload: "x"}))
	next(t, host2)
	h.unregister(phone)
	if s := h.sessions[sid]; s.phone != nil || s.phoneAway.IsZero() {
		t.Fatalf("session after the phone's only live connection left: phone %p", s.phone)
	}
	if m := next(t, host2); m.T != proto.TBye || m.Err != "peer-gone" {
		t.Fatalf("PC got %s %q, want bye peer-gone", m.T, m.Err)
	}
}

func TestTURNNeedsAcceptedSessionOfThatPhone(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-turn-check"
	h.dispatch(phone, msg(proto.TConnect, sid, proto.Connect{HostID: hostA}))
	next(t, host)
	user := turnUser(h.iceFor(phoneA, sid))
	if turnOK(h, user) {
		t.Fatal("credentials work before the PC accepted")
	}
	h.dispatch(host, proto.Msg{T: proto.TAccept, Sid: sid})
	next(t, phone)
	if !turnOK(h, user) {
		t.Fatal("credentials refused after the PC accepted")
	}
	if turnOK(h, turnUser(h.iceFor(phoneB, sid))) {
		t.Fatal("another phone's credentials for the session accepted")
	}
}

func TestSweep(t *testing.T) {
	h := testHub(false, hostA)
	now := time.Now()
	h.sessions = map[string]*session{
		"phone-away-long": {accepted: true, created: now, phoneAway: now.Add(-16 * time.Minute)},
		"pc-away-long":    {accepted: true, created: now, hostAway: now.Add(-16 * time.Minute)},
		"away-short":      {accepted: true, created: now, phoneAway: now.Add(-10 * time.Minute), hostAway: now.Add(-time.Minute)},
		"open-long":       {created: now.Add(-3 * time.Minute)},
		"open-short":      {created: now.Add(-time.Minute)},
		"day-old":         {accepted: true, created: now.Add(-25 * time.Hour)},
		"running":         {accepted: true, created: now.Add(-5 * time.Hour)},
	}
	h.pending = map[string]*pairing{
		"gone": {until: now.Add(-time.Second)},
		"kept": {until: now.Add(time.Second)},
	}
	h.asks = map[string]*bucket{
		"192.0.2.1": {at: now.Add(-addrAskBurst/addrAskRate*time.Second - time.Second)}, // full again by now
		"192.0.2.2": {at: now.Add(-time.Second)},
	}
	h.sweep(now)
	for sid, want := range map[string]bool{
		"phone-away-long": false, "pc-away-long": false, "away-short": true,
		"open-long": false, "open-short": true, "day-old": false, "running": true,
	} {
		if got := h.sessions[sid] != nil; got != want {
			t.Errorf("session %s kept: %v, want %v", sid, got, want)
		}
	}
	if h.pending["gone"] != nil || h.pending["kept"] == nil {
		t.Error("pairings swept wrong")
	}
	if h.asks["192.0.2.1"] != nil || h.asks["192.0.2.2"] == nil {
		t.Error("address buckets swept wrong")
	}
}

// One address's connections share a limit on connects and unpairs: a phone's
// key costs nothing, and each connection has buckets of its own.
func TestAddrAskLimit(t *testing.T) {
	h := testHub(false, hostA)
	now := time.Now()
	// Each unpair that gets through is answered: the PC is offline.
	unpair := proto.New(proto.TUnpair, proto.Unpair{HostID: hostB, Sig: "c2ln"})
	answered := 0
	for i := 0; i < 4; i++ {
		p := newClient(fmt.Sprintf("%032x", i), proto.RolePhone, "p", "pub", "198.51.100.7")
		for j := 0; j < askBurst; j++ {
			h.handle(p, unpair, now)
		}
		answered += len(p.out)
	}
	if answered != addrAskBurst {
		t.Fatalf("%d unpairs from one address went through at once, want %d", answered, addrAskBurst)
	}
	// Another address is not held back.
	other := newClient(phoneB, proto.RolePhone, "q", "pub", "198.51.100.8")
	h.handle(other, unpair, now)
	if len(other.out) != 1 {
		t.Fatal("an unpair from another address was dropped")
	}
	// A second later the address has one more.
	p := newClient(phoneA, proto.RolePhone, "p", "pub", "198.51.100.7")
	for j := 0; j < 3; j++ {
		h.handle(p, unpair, now.Add(time.Second))
	}
	if len(p.out) != addrAskRate {
		t.Fatalf("%d unpairs went through a second later, want %d", len(p.out), addrAskRate)
	}
}

func TestConnectLimits(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	big := json.RawMessage(`"` + strings.Repeat("x", maxOpts) + `"`)
	h.dispatch(phone, msg(proto.TConnect, "s-too-large", proto.Connect{HostID: hostA, Opts: big}))
	if m := next(t, phone); m.T != proto.TError || m.Err != "too-large" || m.Sid != "s-too-large" {
		t.Fatalf("phone got %s %q, want error too-large", m.T, m.Err)
	}
	none(t, host)

	for i := 0; i < maxOpenConnects; i++ {
		h.dispatch(phone, msg(proto.TConnect, fmt.Sprintf("s-open-%d", i), proto.Connect{HostID: hostA}))
		next(t, host)
	}
	h.dispatch(phone, msg(proto.TConnect, "s-one-more", proto.Connect{HostID: hostA}))
	if m := next(t, phone); m.T != proto.TError || m.Err != "too-many-connects" {
		t.Fatalf("phone got %s %q, want error too-many-connects", m.T, m.Err)
	}
	none(t, host)
	// One accepted: room for another.
	h.dispatch(host, proto.Msg{T: proto.TAccept, Sid: "s-open-0"})
	next(t, phone)
	h.dispatch(phone, msg(proto.TConnect, "s-one-more", proto.Connect{HostID: hostA}))
	if m := next(t, host); m.T != proto.TConnect {
		t.Fatalf("host got %s, want connect", m.T)
	}
}

// A connect whose sid is a session's already, another phone's or the
// phone's own sent again, is answered host-offline about that sid although
// the PC is here (see fail): it goes to no PC, and the session is left as it
// was.
func TestConnectSidInUse(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	other := joined(t, h, phoneB, proto.RolePhone)
	const sid = "s-in-use"
	user := accepted(t, h, phone, host, sid)
	was := *h.sessions[sid]
	for _, c := range []*client{other, phone} {
		h.dispatch(c, msg(proto.TConnect, sid, proto.Connect{HostID: hostA}))
		if m := next(t, c); m.T != proto.TError || m.Err != "host-offline" || m.Sid != sid {
			t.Fatalf("phone %s got %s %q (sid %q), want error host-offline about %s", c.id, m.T, m.Err, m.Sid, sid)
		}
		none(t, c)
		none(t, host)
		if s := h.sessions[sid]; s == nil || *s != was {
			t.Fatalf("phone %s's connect changed the session", c.id)
		}
	}
	if !turnOK(h, user) {
		t.Fatal("the session's credentials no longer work")
	}
}

// Where anyone may register a PC (no allow list), anyone's PC may accept
// every connect of its own phones, and the server keep each such session a
// day. One address has no more than maxAddrSessions sessions, accepted or
// not, on all its connections; a PC no more than maxHostSessions accepted
// ones, whatever addresses its phones come from. Others' connects go
// through all the same.
func TestSessionCaps(t *testing.T) {
	h := testHub(false)
	pc, mine := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	rogue := joined(t, h, hostB, proto.RoleHost)
	const crowd = "198.51.100.66"
	phones := make([]*client, 4)
	for i := range phones {
		phones[i] = joined(t, h, fmt.Sprintf("%032x", 0x100+i), proto.RolePhone)
		phones[i].addr = crowd
	}
	for i := 0; i < maxAddrSessions; i++ {
		accepted(t, h, phones[i%len(phones)], rogue, fmt.Sprintf("s-crowd-%d", i))
	}
	// Another from that address, on one of its connections or a new one, is
	// refused, whatever PC it is for.
	late := joined(t, h, phoneB, proto.RolePhone)
	late.addr = crowd
	for _, p := range []*client{phones[0], late} {
		h.dispatch(p, msg(proto.TConnect, "s-crowd-more", proto.Connect{HostID: hostA}))
		if m := next(t, p); m.T != proto.TError || m.Err != "too-many-sessions" || m.Sid != "s-crowd-more" {
			t.Fatalf("phone got %s %q, want error too-many-sessions", m.T, m.Err)
		}
	}
	none(t, rogue)
	none(t, pc)
	// Another address's go through.
	accepted(t, h, mine, pc, "s-my-session")
	// Once one of the address's sessions ends, it may have another.
	h.dispatch(rogue, proto.Msg{T: proto.TBye, Sid: "s-crowd-0"})
	if m := next(t, phones[0]); m.T != proto.TBye {
		t.Fatalf("phone got %s, want the PC's bye", m.T)
	}
	accepted(t, h, late, rogue, "s-crowd-more")

	// A PC that accepts sessions of phones from many addresses, each within
	// its limit, keeps maxHostSessions of them: past that, its oldest go.
	h = testHub(false)
	pc, mine = joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	rogue = joined(t, h, hostB, proto.RoleHost)
	t0 := time.Now()
	const extra = 10
	for i := 0; i < maxHostSessions+extra; i++ {
		p := joined(t, h, fmt.Sprintf("%032x", 0x200+i), proto.RolePhone)
		p.addr = fmt.Sprintf("192.0.2.%d", i)
		sid := fmt.Sprintf("s-rogue-%03d", i)
		accepted(t, h, p, rogue, sid)
		if s := h.sessions[sid]; s != nil {
			s.created = t0.Add(time.Duration(i) * time.Millisecond) // (one after the other, as they would be)
		}
	}
	if n := len(h.sessions); n != maxHostSessions {
		t.Fatalf("the server keeps %d of the PC's sessions, want %d", n, maxHostSessions)
	}
	for i := 0; i < maxHostSessions+extra; i++ {
		sid := fmt.Sprintf("s-rogue-%03d", i)
		if kept := h.sessions[sid] != nil; kept != (i >= extra) {
			t.Errorf("session %s kept: %v", sid, kept)
		}
	}
	// It has no relay with a session it lost (credentials are only given
	// with an allow list or -open: these are checked as if they had been).
	h.open = true
	if turnOK(h, turnUser(h.iceFor(fmt.Sprintf("%032x", 0x200), "s-rogue-000"))) {
		t.Fatal("credentials of a session the PC lost still work")
	}
	if !turnOK(h, turnUser(h.iceFor(fmt.Sprintf("%032x", 0x200+extra), fmt.Sprintf("s-rogue-%03d", extra)))) {
		t.Fatal("credentials of a session the PC keeps refused")
	}
	// Another PC's sessions are not its.
	accepted(t, h, mine, pc, "s-my-session")
	if h.sessions["s-my-session"] == nil {
		t.Fatal("another PC's session went")
	}
}

func TestFloodDoesNotDropPC(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-flood-1"
	accepted(t, h, phone, host, sid)
	for i := 0; i < 3*queueLen; i++ {
		h.dispatch(phone, msg(proto.TSignal, sid, proto.Signal{Kind: "candidate", Payload: "x"}))
	}
	select {
	case <-host.done:
		t.Fatal("the PC was dropped as a slow consumer")
	default:
	}
	if n := len(host.out); n > queueLen/2 {
		t.Fatalf("the PC's queue holds %d messages from the phone, want at most %d", n, queueLen/2)
	}
	// Meanwhile the PC's queue is too full for another phone's connect:
	// that phone hears so, and nothing of it stays behind.
	other := joined(t, h, phoneB, proto.RolePhone)
	h.dispatch(other, msg(proto.TConnect, "s-flood-2", proto.Connect{HostID: hostA}))
	if m := next(t, other); m.T != proto.TError || m.Err != "host-busy" {
		t.Fatalf("phone got %s %q, want error host-busy", m.T, m.Err)
	}
	if h.sessions["s-flood-2"] != nil {
		t.Fatal("a connect the PC never got left a session behind")
	}
}

// Strangers' connects to a PC from many addresses, each within its
// address's limits, have the PC answer each with a reject: more answers than
// the PC may send messages, and none of them counts against that. What it
// says to its own phone meanwhile gets through, and the strangers' sessions
// end as the PC rejects them.
func TestPCRejectsAreFree(t *testing.T) {
	h := testHub(false, hostA)
	host, owner := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	strangers := make([]*client, 3*msgRate)
	for i := range strangers {
		strangers[i] = joined(t, h, fmt.Sprintf("%032x", i+1), proto.RolePhone)
		strangers[i].addr = fmt.Sprintf("192.0.2.%d", i+1)
	}
	t0 := time.Now()
	const seconds = 5
	for sec := 0; sec < seconds; sec++ {
		at := t0.Add(time.Duration(sec) * time.Second)
		for i, s := range strangers {
			h.handle(s, msg(proto.TConnect, fmt.Sprintf("s-stranger-%d-%d", sec, i), proto.Connect{HostID: hostA}), at)
			// The PC refuses a phone it has not paired, at once.
			m := next(t, host)
			if m.T != proto.TConnect {
				t.Fatalf("second %d, stranger %d: PC got %s, want its connect", sec, i, m.T)
			}
			h.handle(host, proto.Msg{T: proto.TReject, Sid: m.Sid, Err: "not-paired"}, at)
			if m := next(t, s); m.T != proto.TReject || m.Sid != fmt.Sprintf("s-stranger-%d-%d", sec, i) {
				t.Fatalf("second %d, stranger %d got %s %s, want the PC's reject", sec, i, m.T, m.Sid)
			}
		}
	}
	if len(h.sessions) != 0 {
		t.Fatalf("%d strangers' sessions kept after the PC rejected them all", len(h.sessions))
	}

	// The owner's session, in the middle of all that.
	at := t0.Add(seconds * time.Second)
	const sid = "p-owner-session"
	h.handle(owner, msg(proto.TConnect, sid, proto.Connect{HostID: hostA}), at)
	if m := next(t, host); m.T != proto.TConnect || m.Sid != sid {
		t.Fatalf("PC got %s %s, want the owner's connect", m.T, m.Sid)
	}
	h.handle(host, proto.Msg{T: proto.TAccept, Sid: sid}, at)
	for i := 0; i < msgRate; i++ {
		h.handle(host, msg(proto.TSignal, sid, proto.Signal{Kind: "candidate", Payload: "x"}), at)
	}
	if m := next(t, owner); m.T != proto.TAccept {
		t.Fatalf("owner got %s, want the PC's accept", m.T)
	}
	if n := drain(owner); n != msgRate {
		t.Fatalf("owner got %d of the PC's %d signals", n, msgRate)
	}

	// Free as they are, another PC's rejects of that session, or of none,
	// go nowhere.
	other := joined(t, h, hostB, proto.RoleHost)
	for i := 0; i < 2*msgBurst; i++ {
		h.handle(other, proto.Msg{T: proto.TReject, Sid: sid, Err: "x"}, at)
		h.handle(other, proto.Msg{T: proto.TReject, Sid: fmt.Sprintf("s-nobody-%d", i)}, at)
	}
	none(t, owner)
	if s := h.sessions[sid]; s == nil || s.host != host {
		t.Fatal("another PC's reject ended the owner's session")
	}
}

func TestRateLimits(t *testing.T) {
	h := testHub(false, hostA)
	phone := joined(t, h, phoneA, proto.RolePhone)
	now := time.Now()
	status := proto.New(proto.TStatus, proto.Status{HostIDs: []string{hostA}})
	for i := 0; i < msgBurst+10; i++ {
		h.handle(phone, status, now)
	}
	if n := drain(phone); n != msgBurst {
		t.Fatalf("%d answers to a burst, want %d", n, msgBurst)
	}
	for i := 0; i < msgRate+10; i++ {
		h.handle(phone, status, now.Add(time.Second))
	}
	if n := drain(phone); n != msgRate {
		t.Fatalf("%d answers a second later, want %d", n, msgRate)
	}

	// Unpairs (and connects) have a tighter limit of their own; with the
	// PC offline each one that gets through is answered host-offline.
	p2 := joined(t, h, phoneB, proto.RolePhone)
	unpair := proto.New(proto.TUnpair, proto.Unpair{HostID: hostB, Sig: "c2ln"})
	for i := 0; i < askBurst+3; i++ {
		h.handle(p2, unpair, now)
	}
	if n := drain(p2); n != askBurst {
		t.Fatalf("%d unpairs went through at once, want %d", n, askBurst)
	}
	for i := 0; i < 3; i++ {
		h.handle(p2, unpair, now.Add(time.Second))
	}
	if n := drain(p2); n != askRate {
		t.Fatalf("%d unpairs went through a second later, want %d", n, askRate)
	}
}

// A status request is answered for what may be PCs' IDs alone: anything
// else would come back larger than it was sent, to be queued for a client
// that need not read it.
func TestStatusAnswersIDsOnly(t *testing.T) {
	h := testHub(false, hostA)
	joined(t, h, hostA, proto.RoleHost)
	phone := joined(t, h, phoneA, proto.RolePhone)
	ids := []string{hostA, hostB, "deadbeef", strings.ToUpper(hostB), hostA + "0"}
	for len(ids) < maxStatusIDs-1 {
		ids = append(ids, strings.Repeat("<", 1900)+fmt.Sprint(len(ids)))
	}
	ids = append(ids, phoneB, strings.Repeat("e", 32)) // the 32nd is answered, the 33rd not
	req := proto.New(proto.TStatus, proto.Status{HostIDs: ids})
	// The request as a client may send it: with "<" as it is, not as
	// json.Marshal escapes it.
	lt, _ := json.Marshal("<")
	if n := len(strings.ReplaceAll(string(req.D), string(lt[1:len(lt)-1]), "<")); n > readLimit {
		t.Fatalf("request of %d bytes", n)
	}
	h.dispatch(phone, req)
	m := next(t, phone)
	var st proto.Status
	if m.T != proto.TStatus || m.Decode(&st) != nil {
		t.Fatalf("phone got %s, want status", m.T)
	}
	want := map[string]bool{hostA: true, hostB: false, phoneB: false}
	if !maps.Equal(st.Online, want) {
		t.Fatalf("online %.40v, want %v", st.Online, want)
	}
	if len(m.D) > 200 {
		t.Fatalf("answer of %d bytes", len(m.D))
	}
	if q := phone.queued.Load(); q != 0 {
		t.Fatalf("%d bytes still counted as queued after the writer took everything", q)
	}

	// A client that asks again and again and reads nothing is dropped
	// when its queue is full, with little queued.
	for i := 0; i < queueLen+1; i++ {
		h.dispatch(phone, req)
	}
	if !phone.closed() {
		t.Fatal("a client that reads nothing kept its connection")
	}
	if q := phone.queued.Load(); q > queueLen*200 {
		t.Fatalf("%d bytes queued for it", q)
	}
}

// What is queued for a client is counted in bytes as well: one that reads
// nothing is dropped once it has maxQueued bytes waiting, however few
// messages that is, and a PC drops what other clients send it once it has
// half as much waiting, rather than be dropped.
func TestQueueBytes(t *testing.T) {
	h := testHub(false) // anyone may register a PC: its messages to its phone are anyone's
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-queue-bytes"
	accepted(t, h, phone, host, sid)
	big := proto.Signal{Kind: "offer", Payload: strings.Repeat("x", 30<<10)}

	// To the PC: passed on up to half of maxQueued.
	for i := 0; i < 8; i++ {
		h.dispatch(phone, msg(proto.TSignal, sid, big))
	}
	if host.closed() {
		t.Fatal("the PC was dropped")
	}
	if n, q := len(host.out), host.queued.Load(); n != 2 || q > maxQueued/2 {
		t.Fatalf("the PC has %d messages, %d bytes queued; want 2, at most %d", n, q, maxQueued/2)
	}
	drain(host)
	if q := host.queued.Load(); q != 0 {
		t.Fatalf("%d bytes counted as queued for the PC after the writer took everything", q)
	}
	h.dispatch(phone, msg(proto.TSignal, sid, big))
	if len(host.out) != 1 {
		t.Fatal("the PC, having taken what it had, got nothing more")
	}

	// To the phone, which reads nothing: dropped past maxQueued.
	for i := 0; i < 3; i++ {
		h.dispatch(host, msg(proto.TSignal, sid, big))
	}
	if phone.closed() {
		t.Fatalf("the phone was dropped with %d bytes queued", phone.queued.Load())
	}
	for i := 0; i < 2 && !phone.closed(); i++ {
		h.dispatch(host, msg(proto.TSignal, sid, big))
	}
	if !phone.closed() {
		t.Fatalf("a phone that reads nothing kept its connection with %d bytes queued", phone.queued.Load())
	}
	if q := phone.queued.Load(); q > maxQueued {
		t.Fatalf("%d bytes queued for the phone, more than %d", q, maxQueued)
	}
}

func TestBucket(t *testing.T) {
	var b bucket
	t0 := time.Now()
	for i := 0; i < 3; i++ {
		if !b.take(t0, 2, 3) {
			t.Fatalf("take %d of a full bucket refused", i)
		}
	}
	if b.take(t0, 2, 3) {
		t.Fatal("empty bucket gave a token")
	}
	if !b.take(t0.Add(500*time.Millisecond), 2, 3) || b.take(t0.Add(500*time.Millisecond), 2, 3) {
		t.Fatal("half a second at 2/s should give exactly one token")
	}
	n := 0
	for b.take(t0.Add(time.Hour), 2, 3) {
		n++
	}
	if n != 3 {
		t.Fatalf("a long wait gave %d tokens, want the burst of 3", n)
	}
}

// pairUpTo runs a pairing up to the phone's confirmation, which the PC
// receives.
func pairUpTo(t *testing.T, h *hub, host, phone *client, code string) {
	t.Helper()
	h.dispatch(host, proto.New(proto.TPairOpen, proto.PairOpen{Code: code, TTL: 60}))
	if m := next(t, host); m.T != proto.TPairOpen {
		t.Fatalf("host got %s, want the pair-open receipt", m.T)
	}
	h.dispatch(phone, proto.New(proto.TPairClaim, proto.PairClaim{Code: code, X: "eA=="}))
	if m := next(t, host); m.T != proto.TPairRequest {
		t.Fatalf("host got %s, want pair-request", m.T)
	}
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phone.id, OK: true, Y: "eQ==", Mac: "bWFj"}))
	if m := next(t, phone); m.T != proto.TPaired {
		t.Fatalf("phone got %s, want paired", m.T)
	}
	h.dispatch(phone, proto.New(proto.TPairConfirm, proto.PairConfirm{HostID: host.id, Mac: "bWFj"}))
	if m := next(t, host); m.T != proto.TPairConfirm {
		t.Fatalf("host got %s, want pair-confirm", m.T)
	}
}

// due has h keep what it would run later, for the test to run when it likes.
func due(h *hub) *[]func() {
	fs := new([]func())
	h.after = func(_ time.Duration, f func()) { *fs = append(*fs, f) }
	return fs
}

// runDue runs what is due, and checks how much that was.
func runDue(t *testing.T, fs *[]func(), want int) {
	t.Helper()
	if len(*fs) != want {
		t.Fatalf("%d things to do later, want %d", len(*fs), want)
	}
	for _, f := range *fs {
		f()
	}
	*fs = nil
}

func TestPairLastWordReachesNextConnection(t *testing.T) {
	h := testHub(false, hostA)
	later := due(h)
	host, p1 := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	pairUpTo(t, h, host, p1, "123")
	runDue(t, later, 0)

	// The phone's connection goes before the PC's last word comes.
	h.unregister(p1)
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, OK: true, HostName: "pc"}))
	p2 := joined(t, h, phoneA, proto.RolePhone)
	// Given a moment after the welcome.
	none(t, p2)
	runDue(t, later, 1)
	m := next(t, p2)
	var pd proto.Paired
	if m.T != proto.TPaired || m.Decode(&pd) != nil || pd.HostID != hostA || pd.Y != "" {
		t.Fatalf("phone's new connection got %s %+v, want the last word", m.T, pd)
	}

	// The phone confirms once more (it did not hear the yes): it hears it
	// now, and the PC, whose exchange is over and which would refuse, is
	// not asked.
	h.dispatch(p2, proto.New(proto.TPairConfirm, proto.PairConfirm{HostID: hostA, Mac: "bWFj"}))
	if m := next(t, p2); m.T != proto.TPaired {
		t.Fatalf("phone got %s %q, want the PC's yes again", m.T, m.Err)
	}
	none(t, host)
	// Nor does a refusal of the PC's, to a confirmation that crossed its
	// yes, undo that.
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, Reason: "pair-rejected"}))
	if m := next(t, p2); m.T != proto.TPaired {
		t.Fatalf("phone got %s %q, want the PC's yes again", m.T, m.Err)
	}

	// A new pairing: the last word of the old one is not given again.
	h.dispatch(host, proto.New(proto.TPairOpen, proto.PairOpen{Code: "456", TTL: 60}))
	next(t, host)
	h.dispatch(p2, proto.New(proto.TPairClaim, proto.PairClaim{Code: "456", X: "eA=="}))
	next(t, host)
	p3 := joined(t, h, phoneA, proto.RolePhone)
	runDue(t, later, 0)
	none(t, p3)
}

// A phone that has its PC's last word, and begins another pairing on a new
// connection (its claim comes with its sign-in): the old word, which the app
// would take for the answer to its new claim, does not reach it.
func TestPairNewClaimEndsLastWord(t *testing.T) {
	for _, code := range []string{"654", "000"} { // a code of the PC's, and a wrong one
		h := testHub(false, hostA)
		later := due(h)
		host, p1 := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
		pairUpTo(t, h, host, p1, "654")
		h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, OK: true, HostName: "pc"}))
		if m := next(t, p1); m.T != proto.TPaired {
			t.Fatalf("phone got %s, want the last word", m.T)
		}
		h.unregister(p1)
		h.dispatch(host, proto.New(proto.TPairOpen, proto.PairOpen{Code: "654", TTL: 60}))
		next(t, host)

		p2 := joined(t, h, phoneA, proto.RolePhone)
		h.dispatch(p2, proto.New(proto.TPairClaim, proto.PairClaim{Code: code, X: "eA=="}))
		if code == "000" {
			if m := next(t, p2); m.T != proto.TError || m.Err != "invalid-code" {
				t.Fatalf("phone got %s %q, want error invalid-code", m.T, m.Err)
			}
		} else if m := next(t, host); m.T != proto.TPairRequest {
			t.Fatalf("host got %s, want pair-request", m.T)
		}
		runDue(t, later, 1)
		none(t, p2)
	}
}

func TestPairConfirmOnlyInPairing(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	// No pairing: the confirmation goes nowhere.
	h.dispatch(phone, proto.New(proto.TPairConfirm, proto.PairConfirm{HostID: hostA, Mac: "bWFj"}))
	none(t, host)
	// Too big a message: neither.
	h.dispatch(phone, proto.New(proto.TPairClaim, proto.PairClaim{Code: "789", X: strings.Repeat("A", maxToken+1)}))
	if m := next(t, phone); m.T != proto.TError || m.Err != "bad-message" {
		t.Fatalf("phone got %s %q, want error bad-message", m.T, m.Err)
	}
	none(t, host)

	pairUpTo(t, h, host, phone, "789")
	// The PC's answer to a claim the phone sent twice comes after its
	// confirmation: an older app would take it for the last word.
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, OK: true, Y: "eTI=", Mac: "bWFj"}))
	none(t, phone)
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, OK: true, HostName: "pc"}))
	if m := next(t, phone); m.T != proto.TPaired {
		t.Fatalf("phone got %s, want the last word", m.T)
	}
}

func TestPairLastWordToEveryConnection(t *testing.T) {
	h := testHub(false, hostA)
	host, p1 := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	pairUpTo(t, h, host, p1, "321")
	// The phone has a second connection by now (the first not yet found
	// dead): the last word goes to both.
	p2 := joined(t, h, phoneA, proto.RolePhone)
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, OK: true, HostName: "pc"}))
	for _, p := range []*client{p1, p2} {
		if m := next(t, p); m.T != proto.TPaired {
			t.Fatalf("phone connection got %s, want the last word", m.T)
		}
	}
	// The code is used up.
	if len(h.codes) != 0 {
		t.Fatalf("codes left after pairing: %v", h.codes)
	}
}

func TestPairOlderPCAndRefusals(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	// A PC from before 2026-12-06 answers the claim with its yes at once:
	// passed on as it always was (the app then says the PC is too old).
	h.dispatch(host, proto.New(proto.TPairOpen, proto.PairOpen{Code: "111", TTL: 60}))
	next(t, host)
	h.dispatch(phone, proto.New(proto.TPairClaim, proto.PairClaim{Code: "111", X: "eA=="}))
	next(t, host)
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, OK: true, HostName: "pc"}))
	var pd proto.Paired
	if m := next(t, phone); m.T != proto.TPaired || m.Decode(&pd) != nil || pd.Y != "" || pd.HostID != hostA {
		t.Fatalf("phone got %s %+v, want paired without y", m.T, pd)
	}
	if len(h.pending) != 0 || len(h.codes) != 0 {
		t.Fatalf("pairing or code left behind: %v %v", h.pending, h.codes)
	}

	// A refusal before the phone confirmed: passed on, and the pairing is
	// over.
	h.dispatch(host, proto.New(proto.TPairOpen, proto.PairOpen{Code: "222", TTL: 60}))
	next(t, host)
	h.dispatch(phone, proto.New(proto.TPairClaim, proto.PairClaim{Code: "222", X: "eA=="}))
	next(t, host)
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, Reason: "too-many-attempts"}))
	if m := next(t, phone); m.T != proto.TError || m.Err != "too-many-attempts" {
		t.Fatalf("phone got %s %q, want error too-many-attempts", m.T, m.Err)
	}
	if len(h.pending) != 0 {
		t.Fatalf("pairing left behind: %v", h.pending)
	}
	// Other reasons reach the app as the one it knows.
	h.dispatch(phone, proto.New(proto.TPairClaim, proto.PairClaim{Code: "222", X: "eA=="}))
	next(t, host)
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneA, Reason: "old-app"}))
	if m := next(t, phone); m.T != proto.TError || m.Err != "pair-rejected" {
		t.Fatalf("phone got %s %q, want error pair-rejected", m.T, m.Err)
	}
	// And a result for a phone with no pairing goes nowhere.
	h.dispatch(host, proto.New(proto.TPairResult, proto.PairResult{PhoneID: phoneB, OK: true, Y: "eQ==", Mac: "bWFj"}))
	none(t, phone)
}

func TestPairClaimPCBusy(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	h.dispatch(host, proto.New(proto.TPairOpen, proto.PairOpen{Code: "333", TTL: 60}))
	next(t, host)
	for len(host.out) < queueLen/2 {
		host.out <- proto.Msg{T: proto.TStatus}
	}
	h.dispatch(phone, proto.New(proto.TPairClaim, proto.PairClaim{Code: "333", X: "eA=="}))
	if m := next(t, phone); m.T != proto.TError || m.Err != "host-busy" {
		t.Fatalf("phone got %s %q, want error host-busy", m.T, m.Err)
	}
	if len(h.pending) != 0 {
		t.Fatal("a claim the PC never got left a pairing behind")
	}
	select {
	case <-host.done:
		t.Fatal("the PC was dropped")
	default:
	}
}

func TestUnpairEndsSessions(t *testing.T) {
	h := testHub(false, hostA)
	host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
	const sid = "s-unpair"
	user := accepted(t, h, phone, host, sid)
	h.dispatch(phone, proto.New(proto.TUnpair, proto.Unpair{HostID: hostA, Sig: "c2ln"}))
	if m := next(t, host); m.T != proto.TUnpair || m.From != phoneA {
		t.Fatalf("host got %s, want unpair", m.T)
	}
	if m := next(t, phone); m.T != proto.TUnpair {
		t.Fatalf("phone got %s, want the unpair receipt", m.T)
	}
	if h.sessions[sid] != nil || turnOK(h, user) {
		t.Fatal("session or credentials outlived unpairing")
	}
}

// An unpair the PC's queue is too full to take does not go on to the PC,
// and the phone is told so (host-busy, about no session) rather than given
// the unpair that says it went on; its sessions with that PC end all the
// same. Once the PC has taken what it had, an unpair goes on to it, and the
// phone is given the unpair.
func TestUnpairPCBusy(t *testing.T) {
	for _, full := range []struct {
		how  string
		fill func(host *client)
	}{
		{"by messages", func(host *client) {
			for len(host.out) < queueLen/2 {
				host.send(proto.Msg{T: proto.TStatus})
			}
		}},
		{"by bytes", func(host *client) { // (in two messages)
			for host.queued.Load() <= maxQueued/2 {
				host.send(msg(proto.TSignal, "s-other", proto.Signal{Kind: "offer", Payload: strings.Repeat("x", maxQueued/4)}))
			}
		}},
	} {
		t.Run(full.how, func(t *testing.T) {
			h := testHub(false, hostA)
			host, phone := joined(t, h, hostA, proto.RoleHost), joined(t, h, phoneA, proto.RolePhone)
			const sid = "s-unpair-busy"
			user := accepted(t, h, phone, host, sid)
			full.fill(host)
			waiting, queued := len(host.out), host.queued.Load()
			unpair := proto.New(proto.TUnpair, proto.Unpair{HostID: hostA, Sig: "c2ln"})

			h.dispatch(phone, unpair)
			if m := next(t, phone); m.T != proto.TError || m.Err != "host-busy" || m.Sid != "" {
				t.Fatalf("phone got %s %q (sid %q), want error host-busy about no session", m.T, m.Err, m.Sid)
			}
			none(t, phone)
			if host.closed() {
				t.Fatal("the PC was dropped")
			}
			if n, q := len(host.out), host.queued.Load(); n != waiting || q != queued {
				t.Fatalf("the PC has %d messages, %d bytes queued; want the %d, %d it had", n, q, waiting, queued)
			}
			if h.sessions[sid] != nil || turnOK(h, user) {
				t.Fatal("session or credentials outlived unpairing")
			}

			drain(host)
			h.dispatch(phone, unpair)
			m := next(t, host)
			var req proto.UnpairReq
			if m.T != proto.TUnpair || m.From != phoneA || m.Decode(&req) != nil ||
				req != (proto.UnpairReq{PhoneID: phoneA, PhonePub: phone.pub, Sig: "c2ln"}) {
				t.Fatalf("PC got %s %+v, want the phone's unpair", m.T, req)
			}
			none(t, host)
			if m := next(t, phone); m.T != proto.TUnpair || m.Err != "" {
				t.Fatalf("phone got %s %q, want the unpair", m.T, m.Err)
			}
			none(t, phone)
		})
	}
}

func TestCleanName(t *testing.T) {
	for in, want := range map[string]string{
		"Pixel 9":               "Pixel 9",
		"a\nb\r\nc":             "a b  c",
		"x\u2028y\x00z\u0085":   "x y z ",
		"我的手机":                  "我的手机",
		strings.Repeat("长", 70): strings.Repeat("长", maxName),
	} {
		got := cleanName(in)
		if got != want || !utf8.ValidString(got) {
			t.Errorf("cleanName(%q) = %q, want %q", in, got, want)
		}
	}
}
