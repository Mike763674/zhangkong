//go:build windows

package host

import (
	"bufio"
	"crypto/ecdsa"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/pion/webrtc/v4"

	"palmdesk/internal/proto"
)

// A signature made the way the phone makes it (Identity.sign in Base.kt:
// SHA256withECDSA, base64 NO_WRAP, the key as X.509 DER), over the strings
// SigHub.connect and bye in Sig.kt put together, checks out here. Made with
// the JDK's own Signature on a key generated for the purpose; the options
// are written as org.json writes them, with a slash and a letter that is
// not ASCII besides, and go once through JSON as the server passes them on.
func TestPhoneSignatureVectors(t *testing.T) {
	const (
		pubB64  = "MFkwEwYHKoZIzj0CAQYIKoZIzj0DAQcDQgAEqpwP4mzTOWBZmfO6cJB+nGon+23v52RDwnKYfAs3bhuxXaASSYzrVd/3eKk+4t62l0wb/bgy3H+yn5X4behvng=="
		hostID  = "0123456789abcdef0123456789abcdef"
		sid     = "p0123456789abcdef01234567"
		ts      = int64(1765000000000)
		oB64    = "eyJ3IjoxMDgwLCJoIjoyNDAwLCJzY2FsZSI6MjUwLCJ2Ijo5LCJtb2RlcyI6W1syNDAwLDEwODBdXSwiZnBzIjoxMjAsImF1ZGlvIjp0cnVlLCJ4IjoiYS9iIMOpIn0="
		optsB64 = "eyJ3IjoxMDgwLCJoIjoyNDAwLCJzY2FsZSI6MjUwLCJ2Ijo5LCJtb2RlcyI6W1syNDAwLDEwODBdXSwiZnBzIjoxMjAsImF1ZGlvIjp0cnVlLCJ4IjoiYS9iIMOpIiwiYXV0aCI6eyJvIjoie1wid1wiOjEwODAsXCJoXCI6MjQwMCxcInNjYWxlXCI6MjUwLFwidlwiOjksXCJtb2Rlc1wiOltbMjQwMCwxMDgwXV0sXCJmcHNcIjoxMjAsXCJhdWRpb1wiOnRydWUsXCJ4XCI6XCJhXC9iIMOpXCJ9IiwidHMiOjE3NjUwMDAwMDAwMDAsInNpZyI6Ik1FVUNJUUNBOGlFSFNRVld2TW9xRXdYd3JENEtZOGd4d2FxdHpNOUNqTTBuNk8zNkZRSWdKRGdvbG5ZMFhYVFBoZE5ZMCtkRHAwZDlEQUNqOW1jT1pKcnlJRHR3dVdZPSJ9fQ=="
		byeEnd  = "MEUCIQCK72TQpbQBofTcJuHjIWnESzW5yhORNum/pbR7R16/PgIgAesfQvth8huWt6A66sO4ov8T2vx7acLAjjAwolcbsoA="
		byeNone = "MEUCIQD7ADtGpSxe2XJ0iF5/4SCpZavi+bphtRj3Z7oTroTktQIgI7Jyr5NycqHKK5oT7rlJ+b3acNapAQDTigKD1MIH2+M="
	)
	unb64 := func(s string) []byte {
		b, err := base64.StdEncoding.DecodeString(s)
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	pub, err := proto.ParsePub(pubB64)
	if err != nil {
		t.Fatal(err)
	}
	// Through the server: the options inside a ConnectReq, and the message
	// as a whole, each marshalled again (which compacts them and escapes
	// what HTML would take for markup).
	wire, err := json.Marshal(proto.Msg{T: proto.TConnect, Sid: sid, D: mustMarshal(t, proto.ConnectReq{PhoneID: proto.IDOf(pubB64), PhonePub: pubB64, Opts: unb64(optsB64)})})
	if err != nil {
		t.Fatal(err)
	}
	var m proto.Msg
	var r proto.ConnectReq
	if json.Unmarshal(wire, &m) != nil || m.Decode(&r) != nil {
		t.Fatal("the connect does not come through")
	}
	outer, auth, ok := splitConnectOpts(r.Opts)
	if !ok || auth == nil {
		t.Fatalf("no signature found: %s", r.Opts)
	}
	if auth.O != string(unb64(oB64)) || auth.TS != ts {
		t.Fatalf("o %q ts %d", auth.O, auth.TS)
	}
	if !proto.Verify(pub, proto.ConnectPayload(hostID, sid, auth.TS, auth.O), auth.Sig) {
		t.Fatal("the phone's signature on its connect does not check out")
	}
	if proto.Verify(pub, proto.ConnectPayload(hostID, sid, auth.TS+1, auth.O), auth.Sig) || proto.Verify(pub, proto.ConnectPayload(hostID, sid, auth.TS, strings.Replace(auth.O, "1080", "1081", 1)), auth.Sig) {
		t.Fatal("a signature checks out for what was not signed")
	}
	var signed ConnectOpts
	if json.Unmarshal([]byte(auth.O), &signed) != nil || signed.W != 1080 || signed.H != 2400 || signed.V != 9 || signed.FPS != 120 || !signed.Audio || len(signed.Modes) != 1 {
		t.Errorf("signed options: %+v", signed)
	}
	if outer.W != 1080 || outer.V != 9 {
		t.Errorf("the options outside (for PCs from before): %+v", outer)
	}
	if !proto.Verify(pub, proto.ByePayload(sid, "end"), byeEnd) || !proto.Verify(pub, proto.ByePayload(sid, ""), byeNone) {
		t.Fatal("the phone's signature on its bye does not check out")
	}
	if proto.Verify(pub, proto.ByePayload(sid, ""), byeEnd) {
		t.Fatal(`a bye signed for "end" checks out for another`)
	}
}

// signingPhone is a paired phone of a test agent, with its key.
type signingPhone struct {
	key *ecdsa.PrivateKey
	id  string
	pub string
}

func pairSigningPhone(t *testing.T, a *Agent) signingPhone {
	t.Helper()
	k, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	p := signingPhone{key: k, pub: proto.PubB64(&k.PublicKey)}
	p.id = proto.IDOf(p.pub)
	if err := a.St.Trust(Phone{ID: p.id, Pub: p.pub, Name: "test", Added: time.Now()}); err != nil {
		t.Fatal(err)
	}
	return p
}

// connect is the phone's request through the server for session sid, as
// the server hands it to the PC: signed for hostID at ts (the options o go
// outside as well), or unsigned when ts is 0.
func (p signingPhone) connect(t *testing.T, hostID, sid string, ts int64, o string) proto.ConnectReq {
	t.Helper()
	opts := json.RawMessage(o)
	if ts != 0 {
		sig, err := proto.Sign(p.key, proto.ConnectPayload(hostID, sid, ts, o))
		if err != nil {
			t.Fatal(err)
		}
		var outer map[string]any
		if err := json.Unmarshal([]byte(o), &outer); err != nil {
			t.Fatal(err)
		}
		outer["auth"] = proto.ConnectAuth{O: o, TS: ts, Sig: sig}
		opts = mustMarshal(t, outer)
	}
	return proto.ConnectReq{PhoneID: p.id, PhonePub: p.pub, PhoneName: "test", Opts: opts}
}

// What a connect through the server must be, from a phone that signs and
// from one that does not (yet), before a session starts on it.
func TestCheckConnect(t *testing.T) {
	a, _ := newPairAgent(t)
	p := pairSigningPhone(t, a)
	host := a.hostID()
	now := time.Now()
	refused := func(what string, r proto.ConnectReq, sid, code string) {
		t.Helper()
		if _, _, _, no := a.checkConnect(sid, r, now); no == nil || no.code != code {
			t.Errorf("%s: %+v, want %q", what, no, code)
		}
	}

	// A stranger, or a paired phone's ID with another key.
	stranger := signingPhone{key: p.key, id: strings.Repeat("ab", 16), pub: p.pub}
	refused("an unpaired phone", stranger.connect(t, host, "s-stranger-1", now.UnixMilli(), `{"w":1}`), "s-stranger-1", "not-paired")

	// A phone from before protocol 9: as it always was, with at most
	// maxModes display sizes.
	many := `{"w":1080,"h":2400,"v":8,"modes":[[1,1],[2,2],[3,3],[4,4],[5,5],[6,6],[7,7],[8,8],[9,9],[10,10]]}`
	pub, opts, signed, no := a.checkConnect("s-unsigned-1", p.connect(t, host, "s-unsigned-1", 0, many), now)
	if no != nil || pub == nil || signed || opts.W != 1080 || opts.V != 8 || len(opts.Modes) != maxModes || opts.Modes[maxModes-1] != [2]int{8, 8} {
		t.Fatalf("unsigned, from a phone that never signed: %v %v %+v", no, signed, opts)
	}
	if a.auth.signedSession("s-unsigned-1") || a.St.PhoneSigns(p.id) {
		t.Fatal("an unsigned request counts as signed")
	}

	// Signed: what was signed counts, not what is outside (which a server
	// could change), and the phone signs its byes in this session.
	r := p.connect(t, host, "s-signed-1", now.UnixMilli(), many)
	var outer map[string]any
	_ = json.Unmarshal(r.Opts, &outer)
	outer["w"] = 7680
	r.Opts = mustMarshal(t, outer)
	_, opts, signed, no = a.checkConnect("s-signed-1", r, now)
	if no != nil || !signed || opts.W != 1080 || len(opts.Modes) != maxModes {
		t.Fatalf("signed: %v %v %+v", no, signed, opts)
	}
	if !a.auth.signedSession("s-signed-1") {
		t.Fatal("a signed request does not count as one")
	}
	refused("the same request again", r, "s-signed-1", "replayed")

	// The phone counts as one that signs once a session it asked for
	// signed is connected, not at the request: until then an unsigned one
	// is taken as before (an app on trial may yet go back to a version that
	// does not sign).
	if a.St.PhoneSigns(p.id) {
		t.Fatal("known to sign before its session connected")
	}
	if _, _, signed, no := a.checkConnect("s-unsigned-2", p.connect(t, host, "s-unsigned-2", 0, `{"w":1080}`), now); no != nil || signed {
		t.Fatalf("unsigned, before a signed session connected: %v %v", no, signed)
	}
	a.markSignsWhenConnected(&Session{done: make(chan struct{}), connected: true}, p.id)
	if !a.St.PhoneSigns(p.id) {
		t.Fatal("not known to sign once its session connected")
	}

	// From now on nothing unsigned from it: a server cannot go back.
	refused("unsigned, from a phone that signs", p.connect(t, host, "s-unsigned-3", 0, `{"w":1080}`), "s-unsigned-3", "signature-required")

	// Signed, but not for this request.
	refused("for another PC", p.connect(t, strings.Repeat("cd", 16), "s-signed-2", now.UnixMilli(), `{"w":1080}`), "s-signed-2", "bad-signature")
	refused("for another session", p.connect(t, host, "s-signed-3", now.UnixMilli(), `{"w":1080}`), "s-signed-4", "bad-signature")
	r = p.connect(t, host, "s-signed-5", now.UnixMilli(), `{"w":1080}`)
	r.Opts = json.RawMessage(strings.Replace(string(r.Opts), `{\"w\":1080}`, `{\"w\":1081}`, 1))
	refused("options changed", r, "s-signed-5", "bad-signature")
	r = p.connect(t, host, "s-signed-6", now.UnixMilli(), `{"w":1080}`)
	r.Opts = json.RawMessage(`{"w":1080,"auth":"yes"}`)
	refused("no signature where one should be", r, "s-signed-6", "bad-signature")

	// Too old, or from too far ahead.
	refused("three minutes old", p.connect(t, host, "s-old-1", now.Add(-3*time.Minute).UnixMilli(), `{"w":1080}`), "s-old-1", "clock-skew")
	refused("three minutes ahead", p.connect(t, host, "s-ahead-1", now.Add(3*time.Minute).UnixMilli(), `{"w":1080}`), "s-ahead-1", "clock-skew")
	if _, _, _, no := a.checkConnect("s-late-1", p.connect(t, host, "s-late-1", now.Add(-time.Minute).UnixMilli(), `{"w":1080}`), now); no != nil {
		t.Errorf("a minute old: %v", no)
	}

	// It is in phones.json, for after the host starts again; pairing the
	// phone again starts it afresh.
	again := &Store{dir: a.St.dir}
	if err := again.loadPhones(nil); err != nil || !again.PhoneSigns(p.id) {
		t.Fatalf("not kept: %v", err)
	}
	if err := a.St.Trust(Phone{ID: p.id, Pub: p.pub, Name: "test", Added: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if a.St.PhoneSigns(p.id) {
		t.Fatal("pairing again keeps it")
	}
	if _, _, _, no := a.checkConnect("s-unsigned-4", p.connect(t, host, "s-unsigned-4", 0, `{"w":1080}`), now); no != nil {
		t.Errorf("unsigned, after pairing again: %v", no)
	}
}

// A phone is known to sign once a session it asked for signed is connected;
// not while it is being set up, nor when it ends without having connected
// (an app's new version on trial that crashed goes back to the one before,
// which may not sign).
func TestMarkSignsWhenConnected(t *testing.T) {
	was := signsPoll
	signsPoll = 10 * time.Millisecond
	defer func() { signsPoll = was }()
	a, logged := newPairAgent(t)
	p := pairSigningPhone(t, a)
	watch := func(s *Session, id string) chan struct{} {
		returned := make(chan struct{})
		go func() {
			a.markSignsWhenConnected(s, id)
			close(returned)
		}()
		return returned
	}
	wait := func(returned chan struct{}) {
		t.Helper()
		select {
		case <-returned:
		case <-time.After(5 * time.Second):
			t.Fatal("still watching")
		}
	}

	// Ends without having connected.
	s := &Session{done: make(chan struct{})}
	returned := watch(s, p.id)
	time.Sleep(50 * time.Millisecond)
	close(s.done)
	wait(returned)
	if a.St.PhoneSigns(p.id) {
		t.Fatal("known to sign after a session that never connected")
	}

	// Connects a while after it starts.
	s = &Session{done: make(chan struct{})}
	returned = watch(s, p.id)
	time.Sleep(50 * time.Millisecond)
	if a.St.PhoneSigns(p.id) {
		t.Fatal("known to sign before its session connected")
	}
	s.mu.Lock()
	s.connected = true
	s.mu.Unlock()
	wait(returned)
	if !a.St.PhoneSigns(p.id) || !strings.Contains(logged.String(), "signs its requests (protocol 9)") {
		t.Fatalf("not known to sign once its session connected: %q", logged.String())
	}

	// Connected, and ended before it was looked at: it counts.
	q := pairSigningPhone(t, a)
	s = &Session{done: make(chan struct{}), connected: true}
	close(s.done)
	a.markSignsWhenConnected(s, q.id)
	if !a.St.PhoneSigns(q.id) {
		t.Fatal("a session that connected and ended does not count")
	}
	a.markSignsWhenConnected(nil, q.id) // no session: nothing to wait for
}

func TestMarkSigns(t *testing.T) {
	st := &Store{dir: t.TempDir()}
	if changed, err := st.MarkSigns("nobody"); changed || err != nil {
		t.Fatalf("a phone not paired: %v %v", changed, err)
	}
	if err := st.Trust(Phone{ID: "a1", Pub: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := st.Trust(Phone{ID: "b2", Pub: "y"}); err != nil {
		t.Fatal(err)
	}
	if changed, err := st.MarkSigns("b2"); !changed || err != nil {
		t.Fatalf("first: %v %v", changed, err)
	}
	if changed, err := st.MarkSigns("b2"); changed || err != nil {
		t.Fatalf("again: %v %v", changed, err)
	}
	if st.PhoneSigns("a1") || !st.PhoneSigns("b2") {
		t.Fatal("the wrong phone")
	}
	b, err := os.ReadFile(filepath.Join(st.dir, "phones.json"))
	if err != nil || strings.Count(string(b), `"signedConnect": true`) != 1 {
		t.Fatalf("phones.json: %s %v", b, err)
	}
	// Not saved, not taken (a damaged list is never written over).
	st.phonesBad = fmt.Errorf("damaged")
	if changed, err := st.MarkSigns("a1"); changed || err == nil || st.PhoneSigns("a1") {
		t.Fatalf("with phones.json damaged: %v %v", changed, err)
	}
}

func TestSeenSessions(t *testing.T) {
	var c connAuth
	now := time.Now()
	if ok, seen := c.take("s-1", now); !ok || seen {
		t.Fatal("a new one")
	}
	if ok, seen := c.take("s-1", now.Add(seenFor-time.Second)); ok || !seen {
		t.Fatal("the same, again")
	}
	if ok, seen := c.take("s-1", now.Add(seenFor)); !ok || seen {
		t.Fatal("the same, long after (its request is stale by then)")
	}
	for i := len(c.seen); i < seenMax; i++ {
		c.take(fmt.Sprint("fill-", i), now)
	}
	if ok, seen := c.take("s-2", now); ok || seen {
		t.Fatal("taken with no room")
	}
	if ok, _ := c.take("s-2", now.Add(seenFor+time.Second)); !ok {
		t.Fatal("not taken once the others expired")
	}
	if len(c.seen) != 2 { // "s-1", taken again later, and "s-2"
		t.Fatalf("%d kept", len(c.seen))
	}
	// Signed sessions: the latest few.
	for i := 0; i < 20; i++ {
		c.noteSigned(fmt.Sprint("sig-", i))
	}
	if !c.signedSession("sig-19") || !c.signedSession("sig-12") || c.signedSession("sig-11") || c.signedSession("") {
		t.Fatal("signed sessions")
	}
}

func TestJudgeBye(t *testing.T) {
	for _, c := range []struct {
		session, signed bool
		err             string
		want            byeVerdict
	}{
		// A phone from before protocol 9: as it always was.
		{false, false, "end", byeEnd},
		{false, false, "", byeLeft},
		{false, false, "peer-gone", byeLink},
		// A phone that signs.
		{true, true, "end", byeEnd},
		{true, true, "", byeLeft},
		{true, false, "end", byeLink},
		{true, false, "", byeLink},
		{true, false, "peer-gone", byeLink}, // the server's own: as it always was
	} {
		if got := judgeBye(c.session, c.signed, c.err); got != c.want {
			t.Errorf("signed session %v, signed %v, %q: %v, want %v", c.session, c.signed, c.err, got, c.want)
		}
	}
}

func TestLogGate(t *testing.T) {
	var g logGate
	now := time.Now()
	pass := func(key string, at time.Duration) (bool, string) { return g.pass(key, now.Add(at)) }
	if ok, note := pass("a", 0); !ok || note != "" {
		t.Fatal("the first line")
	}
	for i := 0; i < 5; i++ {
		if ok, _ := pass("a", time.Second); ok {
			t.Fatal("a second line within the minute")
		}
	}
	if ok, note := pass("a", time.Minute); !ok || !strings.Contains(note, "5 more like it") {
		t.Fatalf("a minute later: %v %q", ok, note)
	}
	// In all, refusalLines a minute: one line for each of as many keys.
	n := 0
	for i := 0; i < 3*refusalLines; i++ {
		if ok, _ := pass(fmt.Sprint("k", i), time.Minute); ok {
			n++
		}
	}
	if n != refusalLines-1 { // "a" took one in this minute
		t.Fatalf("%d lines in a minute", n)
	}
	if ok, note := pass("z", 2*time.Minute); !ok || !strings.Contains(note, fmt.Sprint(2*refusalLines+1, " lines like it about others")) {
		t.Fatalf("the next minute: %v %q", ok, note)
	}
	// No more than refusalKeys kept at once.
	for i := 0; i < 2*refusalKeys; i++ {
		g.pass(fmt.Sprint("many", i), now.Add(time.Duration(10+i)*time.Minute))
	}
	if len(g.keys) > refusalKeys {
		t.Fatalf("%d keys kept", len(g.keys))
	}
}

// A signal the server sends again does no more than the first time: a
// second answer is dropped (with one line, as the gate lets it), and the
// candidates kept for the answer are few however many come.
func TestSignalsSentAgain(t *testing.T) {
	a, logged := newPairAgent(t)
	now := time.Now()
	s := &Session{a: a, sid: "p0123456789abcdef01234567", log: log.New(logged, "", 0), t0: now.Add(-time.Second)}
	if !s.firstAnswer(now) || s.tAnswer != time.Second {
		t.Fatalf("the first answer: %v", s.tAnswer)
	}
	s.remoteSet = true // as OnSignal sets it once the answer is in
	for i := 0; i < 5; i++ {
		if s.firstAnswer(now.Add(time.Second)) {
			t.Fatal("an answer taken again")
		}
	}
	if n := strings.Count(logged.String(), "dropped an answer sent again"); n != 1 || s.tAnswer != time.Second {
		t.Fatalf("%d lines, %v: %q", n, s.tAnswer, logged.String())
	}

	s.remoteSet = false
	c := webrtc.ICECandidateInit{Candidate: "candidate:1 1 udp 2130706431 192.0.2.1 5000 typ host"}
	for i := 0; i < 1000; i++ {
		if !s.holdCandidate(c) {
			t.Fatal("not kept before the answer")
		}
	}
	if len(s.pending) != maxPendingCandidates {
		t.Fatalf("%d kept", len(s.pending))
	}
	s.remoteSet = true
	if s.holdCandidate(c) {
		t.Fatal("kept after the answer")
	}
}

// A connect through the server that is not a paired phone's, or not signed
// as it must be, is refused, and the lines about it are few however many
// come (a server, or anyone who can reach it, may send them as fast as it
// likes); the name a server gives goes into the log on one line.
func TestRefusedConnectsLogged(t *testing.T) {
	a, logged := newPairAgent(t)
	p := pairSigningPhone(t, a)
	a.noteSigns(p.id) // as once a session it asked for signed connected
	if !a.St.PhoneSigns(p.id) {
		t.Fatal("not known to sign")
	}
	stranger, _ := proto.NewKey()
	spub := proto.PubB64(&stranger.PublicKey)
	for i := 0; i < 100; i++ {
		a.handle(proto.Msg{T: proto.TConnect, Sid: fmt.Sprintf("s-flood-%03d", i), D: mustMarshal(t, proto.ConnectReq{PhoneID: proto.IDOf(spub), PhonePub: spub, PhoneName: "x\nforged"})})
		a.handle(proto.Msg{T: proto.TConnect, Sid: fmt.Sprintf("s-unsig-%03d", i), D: mustMarshal(t, p.connect(t, a.hostID(), "", 0, `{"w":1}`))})
	}
	// Not even a session id.
	a.handle(proto.Msg{T: proto.TConnect, Sid: "", D: mustMarshal(t, proto.ConnectReq{PhoneID: "y\nforged", PhonePub: spub})})
	lines := strings.Split(strings.TrimSuffix(logged.String(), "\n"), "\n")
	var unpaired, unsigned int
	for _, l := range lines {
		switch {
		case strings.Contains(l, "rejected unpaired phone "+proto.IDOf(spub)):
			unpaired++
		case strings.Contains(l, "refused phone "+p.id) && strings.Contains(l, "not signed"):
			unsigned++
		case strings.Contains(l, "signs its requests (protocol 9)"):
		default:
			t.Errorf("line %q", l)
		}
	}
	if unpaired != 1 || unsigned != 1 {
		t.Errorf("%d and %d lines for 100 requests each: %q", unpaired, unsigned, logged.String())
	}
	if strings.Contains(logged.String(), "forged") {
		t.Errorf("log: %q", logged.String())
	}
}

// Requests in the names of phones not paired, each in another's (anyone
// who can reach the server can send those, as many as it likes), use up
// lines of their own: a paired phone's refused request still has its line
// after them, and so does an unpairing of it that did not check out.
func TestStrangersLeaveRoomInTheLog(t *testing.T) {
	a, logged := newPairAgent(t)
	p := pairSigningPhone(t, a)
	a.noteSigns(p.id)
	for i := 0; i < 3*refusalLines; i++ {
		id := fmt.Sprintf("%032x", i)
		a.handle(proto.Msg{T: proto.TConnect, Sid: fmt.Sprintf("s-stranger-%03d", i), D: mustMarshal(t, proto.ConnectReq{PhoneID: id, PhonePub: "x"})})
		a.handle(proto.New(proto.TUnpair, proto.UnpairReq{PhoneID: id, PhonePub: "x"}))
	}
	a.handle(proto.Msg{T: proto.TConnect, Sid: "s-paired-000", D: mustMarshal(t, p.connect(t, a.hostID(), "", 0, `{"w":1}`))})
	a.handle(proto.New(proto.TUnpair, proto.UnpairReq{PhoneID: p.id, PhonePub: p.pub, Sig: "AA=="}))
	got := logged.String()
	if n := strings.Count(got, "rejected unpaired phone") + strings.Count(got, "no phone paired with this PC has that id"); n != refusalLines {
		t.Errorf("%d lines about phones not paired, want %d", n, refusalLines)
	}
	if !strings.Contains(got, "refused phone "+p.id+"'s request") || !strings.Contains(got, "ignored a request for "+p.id+" with a bad signature") {
		t.Errorf("the paired phone's lines are missing: %q", got)
	}
	if _, ok := a.St.PhonePub(p.id, p.pub); !ok {
		t.Error("an unpairing with a bad signature was taken")
	}
}

// What the PC says about a session on the local network carries its
// signature over what the phone reads (Lan.kt checks it the same way);
// signals are left as they are.
func TestLanSigned(t *testing.T) {
	a, _ := newPairAgent(t)
	id := a.hostID()
	check := func(m proto.Msg) {
		t.Helper()
		b, _ := json.Marshal(a.lanSigned(id, m))
		var got proto.Msg
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		if got.T != m.T || got.Sid != m.Sid {
			t.Fatalf("%+v became %+v", m, got)
		}
		if !proto.Verify(&a.St.Key.PublicKey, proto.LanCtlPayload(id, got.Sid, got.T, got.Err), signatureIn(got.D)) {
			t.Fatalf("%s %q: the signature does not check out", got.T, got.Err)
		}
		if proto.Verify(&a.St.Key.PublicKey, proto.LanCtlPayload(id, got.Sid+"x", got.T, got.Err), signatureIn(got.D)) {
			t.Fatal("it checks out for another session")
		}
	}
	sid := "p0123456789abcdef01234567"
	check(proto.Msg{T: proto.TAccept, Sid: sid})
	check(proto.Msg{T: proto.TReject, Sid: sid, Err: "not-paired"})
	check(proto.Msg{T: proto.TBye, Sid: sid, Err: "display: 参数错误 <&>"})
	check(proto.Msg{T: proto.TBye, Sid: sid, Err: "not \xff UTF-8"})
	check(proto.Msg{T: proto.TError, Sid: sid, Err: "x", D: json.RawMessage(`{"ice":[]}`)})
	sg := proto.Msg{T: proto.TSignal, Sid: sid, D: json.RawMessage(`{"kind":"offer"}`)}
	if got := a.lanSigned(id, sg); string(got.D) != string(sg.D) {
		t.Fatalf("a signal changed: %s", got.D)
	}
	var e struct {
		Ice json.RawMessage `json:"ice"`
	}
	if json.Unmarshal(a.lanSigned(id, proto.Msg{T: proto.TError, Sid: sid, D: json.RawMessage(`{"ice":[1]}`)}).D, &e) != nil || string(e.Ice) != "[1]" {
		t.Fatal("what D had is lost")
	}
}

// On the local network the PC says which protocol it speaks in its hello,
// and its refusal is signed.
func TestLanHelloAndSignedReject(t *testing.T) {
	a, _ := newPairAgent(t)
	ls := &lanServer{recent: map[string][]time.Time{}, logged: map[string]time.Time{}}
	pc, phone := net.Pipe()
	done := make(chan struct{})
	go func() {
		a.lanConn(ls, pc)
		close(done)
	}()
	defer func() {
		phone.Close()
		<-done
	}()
	_ = phone.SetDeadline(time.Now().Add(5 * time.Second))
	rd := bufio.NewReader(phone)
	line, err := rd.ReadBytes('\n')
	if err != nil {
		t.Fatal(err)
	}
	var hello proto.Msg
	var h lanHello
	if json.Unmarshal(line, &hello) != nil || hello.Decode(&h) != nil || h.V != ProtocolVersion || h.ID != a.hostID() {
		t.Fatalf("hello: %s", line)
	}
	stranger, _ := proto.NewKey()
	spub := proto.PubB64(&stranger.PublicKey)
	sid := "p0123456789abcdef01234567"
	b, _ := json.Marshal(proto.Msg{T: proto.TConnect, Sid: sid, D: mustMarshal(t, lanConnect{Phone: proto.IDOf(spub), Pub: spub, Opts: "{}"})})
	if _, err := phone.Write(append(b, '\n')); err != nil {
		t.Fatal(err)
	}
	line, _ = rd.ReadBytes('\n')
	var got proto.Msg
	if json.Unmarshal(line, &got) != nil || got.T != proto.TReject || got.Err != "not-paired" {
		t.Fatalf("answer: %s", line)
	}
	if !proto.Verify(&a.St.Key.PublicKey, proto.LanCtlPayload(a.hostID(), sid, "reject", "not-paired"), signatureIn(got.D)) {
		t.Fatalf("the refusal is not signed: %s", line)
	}
}

// What comes through the server for a session on the local network, a bye
// or a signal with its session id, is left alone: that session's signaling
// is the direct link's (a server that learned the id could end it, or have
// it log and drop a signal of its making, otherwise). The same to a session
// through the server is taken: the log says so (this bye is not signed, the
// signal badly). Ending either does nothing here: no display, no connection.
func TestServerLeavesLanSessionAlone(t *testing.T) {
	a, logged := newPairAgent(t)
	p := pairSigningPhone(t, a)
	pub, err := proto.ParsePub(p.pub)
	if err != nil {
		t.Fatal(err)
	}
	sid := "p0123456789abcdef01234567"
	a.auth.noteSigned(sid) // its phone signs its byes: one without its signature is said in the log
	bye := proto.Msg{T: proto.TBye, Sid: sid, Err: "end"}
	signal := proto.Msg{T: proto.TSignal, Sid: sid, D: mustMarshal(t, proto.Signal{Kind: "answer", Payload: "v=0", Sig: "AA=="})}
	for _, via := range []string{"lan", "server"} {
		s := &Session{a: a, sid: sid, phoneID: p.id, phonePub: pub, via: via, log: log.New(logged, "", 0), done: make(chan struct{})}
		s.once.Do(func() {}) // CloseWith does nothing
		a.mu.Lock()
		a.sess = s
		a.mu.Unlock()
		a.handle(bye)
		a.handle(signal)
		got := logged.String()
		switch {
		case via == "lan" && got != "":
			t.Fatalf("a session on the local network took the server's word: %q", got)
		case via == "server" && (!strings.Contains(got, "without the phone's signature") || !strings.Contains(got, "dropped answer with a bad signature")):
			t.Fatalf("a session through the server did not: %q", got)
		}
	}
}

// On the local network a phone that says 9 in its request (which it signs)
// signs its bye there too: a bye without its signature, or with one made
// for another bye, ends nothing; from a phone before 9 any bye does, as
// always. Such a phone is noted as one that signs once its session is
// connected (markSignsWhenConnected).
func TestLanByeAndOpts(t *testing.T) {
	k, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	other, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	sid := "p0123456789abcdef01234567"
	bye := func(err string, key *ecdsa.PrivateKey, signSid, signErr string) proto.Msg {
		m := proto.Msg{T: proto.TBye, Sid: sid, Err: err}
		if key != nil {
			sig, e := proto.Sign(key, proto.ByePayload(signSid, signErr))
			if e != nil {
				t.Fatal(e)
			}
			m.D = mustMarshal(t, proto.Signed{Sig: sig})
		}
		return m
	}
	for _, c := range []struct {
		what  string
		signs bool
		m     proto.Msg
		want  bool
	}{
		{"before 9, unsigned", false, bye("end", nil, "", ""), true},
		{"before 9, with a D of another kind", false, proto.Msg{T: proto.TBye, Sid: sid, D: json.RawMessage(`"x"`)}, true},
		{"signed", true, bye("end", k, sid, "end"), true},
		{"signed, without err", true, bye("", k, sid, ""), true},
		{"unsigned", true, bye("end", nil, "", ""), false},
		{"signed for another err", true, bye("end", k, sid, ""), false},
		{"signed for another session", true, bye("end", k, "p0123456789abcdef01234568", "end"), false},
		{"signed by another key", true, bye("end", other, sid, "end"), false},
		{"with a D of another kind", true, proto.Msg{T: proto.TBye, Sid: sid, Err: "end", D: json.RawMessage(`"x"`)}, false},
	} {
		if got := lanByeCounts(c.signs, &k.PublicKey, c.m); got != c.want {
			t.Errorf("%s: %v", c.what, got)
		}
	}

	opts, signs, ok := lanOpts(`{"w":1080,"h":2400,"v":9,"modes":[[1,1],[2,2],[3,3],[4,4],[5,5],[6,6],[7,7],[8,8],[9,9],[10,10]]}`)
	if !ok || !signs || opts.W != 1080 || opts.V != 9 || len(opts.Modes) != maxModes {
		t.Errorf("protocol 9: %v %v %+v", ok, signs, opts)
	}
	if _, signs, ok := lanOpts(`{"w":1080,"h":2400,"v":8}`); !ok || signs {
		t.Errorf("protocol 8: %v %v", ok, signs)
	}
	if _, signs, ok := lanOpts(`{"w":1080}`); !ok || signs {
		t.Errorf("no protocol: %v %v", ok, signs)
	}
	if _, _, ok := lanOpts(`{"w":`); ok {
		t.Error("options that cannot be read")
	}
}
