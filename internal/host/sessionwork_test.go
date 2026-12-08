//go:build windows

package host

import (
	"context"
	"crypto/ecdsa"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"palmdesk/internal/proto"
)

// fakeSessions has startSession make sessions that need no display,
// network or codec file, and whose end does nothing (their CloseWith has
// run, as it were), and has it set none going: the sessions it would set
// going come out of the channel returned (each from a goroutine of its own,
// so in any order). Their done is closed as the test ends
// (markSignsWhenConnected watches it).
func fakeSessions(t *testing.T, logged *syncBuffer) <-chan *Session {
	t.Helper()
	wasMake, wasRun := makeSession, runSession
	var mu sync.Mutex
	var made []*Session
	t.Cleanup(func() {
		makeSession, runSession = wasMake, wasRun
		mu.Lock()
		defer mu.Unlock()
		for _, s := range made {
			close(s.done)
		}
	})
	started := make(chan *Session, 16)
	makeSession = func(a *Agent, sid, phoneID, phoneName string, pub *ecdsa.PublicKey, opts ConnectOpts, ice []proto.ICEServer, out func(proto.Msg) error, via string) *Session {
		s := &Session{a: a, sid: sid, phoneID: phoneID, phoneName: phoneName, phonePub: pub, opts: opts, ice: ice, out: out, via: via, log: log.New(logged, "["+sid+"] ", 0), done: make(chan struct{})}
		s.once.Do(func() {})
		mu.Lock()
		made = append(made, s)
		mu.Unlock()
		return s
	}
	runSession = func(s *Session) { started <- s }
	return started
}

// A request through the server waits for the session before it to end,
// which may take a while (its encoder and its connection closing, its bye
// on its way; not its display going idle, nor the icons going back, which
// go on by themselves); the server connection's loop goes on meanwhile.
// The requests are carried out in the order they came, the later one last,
// and a signal or a bye that came right behind a request reaches the
// session it asked for, once that is made.
func TestSessionsOffTheServerLoop(t *testing.T) {
	a, logged := newPairAgent(t)
	started := fakeSessions(t, logged)
	p := pairSigningPhone(t, a)
	fs := newFakeServer(t)
	c := fs.dial(t, a)
	a.mu.Lock()
	a.sig = c
	a.mu.Unlock()

	// The session before is ending slowly: as after the phone's "end" a
	// moment ago, which gives the display back at once.
	old := &Session{a: a, sid: "p0123456789abcdef00000000", phoneID: p.id, via: "server", done: make(chan struct{})}
	a.mu.Lock()
	a.sess = old
	a.mu.Unlock()
	release, ending := make(chan struct{}), make(chan struct{})
	var freed sync.Once
	free := func() { freed.Do(func() { close(release) }) }
	go old.once.Do(func() {
		close(old.done)
		close(ending)
		<-release
		a.clearSession(old)
	})
	<-ending

	ctx, cancel := context.WithCancel(context.Background())
	served := make(chan bool, 1)
	go func() { served <- a.serve(ctx, c) }()
	defer func() {
		cancel()
		select {
		case <-served:
		case <-time.After(10 * time.Second):
			t.Error("serve did not return")
		}
	}()
	defer free() // first, should the test end before it frees it below

	host, now := a.hostID(), time.Now().UnixMilli()
	sidA, sidB := "p0123456789abcdef0000000a", "p0123456789abcdef0000000b"
	connect := func(sid string) proto.Msg {
		return proto.Msg{T: proto.TConnect, Sid: sid, D: mustMarshal(t, p.connect(t, host, sid, now, `{"w":1080,"h":2400,"v":9}`))}
	}
	fs.toClient <- connect(sidA)
	// Right behind it, before its session is made: a signal (with a bad
	// signature, which the session says in the log).
	fs.toClient <- proto.Msg{T: proto.TSignal, Sid: sidA, D: mustMarshal(t, proto.Signal{Kind: "answer", Payload: "v=0", Sig: "AA=="})}
	fs.toClient <- connect(sidB)
	// A bye without the phone's signature (said in the log, and taken for
	// no more than a lost link), for a session not made yet either.
	fs.toClient <- proto.Msg{T: proto.TBye, Sid: sidB, Err: "gave up"}
	fs.toClient <- proto.Msg{T: proto.TError, Err: "kept"}
	waitLog(t, logged, "server error: kept") // the loop went on
	select {
	case s := <-started:
		t.Fatalf("session %s started while the one before was ending", s.sid)
	case m := <-fs.fromClient:
		t.Fatalf("sent %s %s while the session before was ending", m.T, m.Sid)
	case <-time.After(200 * time.Millisecond):
	}

	free()
	for _, want := range []string{sidA, sidB} {
		if m := fs.next(t, proto.TAccept); m.Sid != want {
			t.Fatalf("accepted %s, want %s", m.Sid, want)
		}
	}
	// Each set going on a goroutine of its own: in either order.
	run := map[string]bool{}
	for len(run) < 2 {
		select {
		case s := <-started:
			run[s.sid] = true
		case <-time.After(10 * time.Second):
			t.Fatalf("started %v, want %s and %s", run, sidA, sidB)
		}
	}
	if !run[sidA] || !run[sidB] {
		t.Fatalf("started %v, want %s and %s", run, sidA, sidB)
	}
	waitLog(t, logged, `a bye ("gave up") without the phone's signature`)
	a.mu.Lock()
	cur := a.sess
	a.mu.Unlock()
	if cur == nil || cur.sid != sidB {
		t.Fatalf("the session is %v, want %s", cur, sidB)
	}
	got := logged.String()
	order := []string{
		"session " + sidA + ": phone " + p.id,
		"[" + sidA + "] dropped answer with a bad signature",
		"session " + sidB + ": phone " + p.id,
		"session " + sidB + `: a bye ("gave up")`,
	}
	at := -1
	for _, s := range order {
		i := strings.Index(got, s)
		if i < 0 || i < at {
			t.Fatalf("%q missing, or not after what came before it: %q", s, got)
		}
		at = i
	}
}

// A request whose connection to the server ended as it waited for its turn
// is dropped (the server told the phone that this PC is gone, and it asks
// again); one whose connection is there is carried out.
func TestRequestOfAConnectionGone(t *testing.T) {
	a, logged := newPairAgent(t)
	started := fakeSessions(t, logged)
	p := pairSigningPhone(t, a)
	request := func(sid string) proto.Msg {
		return proto.Msg{T: proto.TConnect, Sid: sid, D: mustMarshal(t, p.connect(t, a.hostID(), sid, time.Now().UnixMilli(), `{"w":1080,"h":2400,"v":9}`))}
	}
	now := func(job func()) { job() }
	gone := make(chan struct{})
	close(gone)
	a.handleWith(request("p0123456789abcdef0000000c"), gone, now)
	a.mu.Lock()
	made := a.sess
	a.mu.Unlock()
	if made != nil || !strings.Contains(logged.String(), "request dropped") {
		t.Fatalf("session %v, log %q", made, logged.String())
	}
	a.handleWith(request("p0123456789abcdef0000000d"), make(chan struct{}), now)
	select {
	case s := <-started:
		if s.sid != "p0123456789abcdef0000000d" {
			t.Fatalf("started %s", s.sid)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("not started")
	}
}

// A phone unpaired as its request waited (for its turn, or for the session
// before to end) gets no session: the unpairing looked for one before it
// was made.
func TestStartSessionOfPhoneUnpairedMeanwhile(t *testing.T) {
	a, logged := newPairAgent(t)
	started := fakeSessions(t, logged)
	var sent []proto.Msg
	out := func(m proto.Msg) error {
		sent = append(sent, m)
		return nil
	}
	p := pairSigningPhone(t, a)
	pub, err := proto.ParsePub(p.pub)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := a.St.Forget(p.id); err != nil {
		t.Fatal(err)
	}
	// It is ended at once (CloseWith, which tells the phone; not the fake
	// session's, see fakeSessions), not accepted, not set going.
	a.startSession("p0123456789abcdef0000000e", p.id, "test", pub, ConnectOpts{}, nil, out, "lan")
	for _, m := range sent {
		if m.T == proto.TAccept {
			t.Fatal("accepted")
		}
	}
	if strings.Contains(logged.String(), "connecting via") {
		t.Fatalf("log %q", logged.String())
	}
	select {
	case s := <-started:
		t.Fatalf("session %s of a phone no longer paired started", s.sid)
	case <-time.After(50 * time.Millisecond):
	}

	q := pairSigningPhone(t, a)
	if pub, err = proto.ParsePub(q.pub); err != nil {
		t.Fatal(err)
	}
	a.startSession("p0123456789abcdef0000000f", q.id, "test", pub, ConnectOpts{}, nil, out, "lan")
	select {
	case s := <-started:
		if s.sid != "p0123456789abcdef0000000f" {
			t.Fatalf("started %s, of the phone no longer paired", s.sid)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("the session of a paired phone did not start")
	}
	if len(sent) == 0 || sent[len(sent)-1].T != proto.TAccept {
		t.Fatalf("sent %+v", sent)
	}
}

// What waits for work on its way (the display going idle, the icons going
// back) waits until there is none, as often as that comes; CloseSession
// waits for it, the host exiting right after.
func TestPendingWait(t *testing.T) {
	var p pending
	if !p.wait(time.Millisecond) {
		t.Fatal("waited with nothing on its way")
	}
	p.add()
	p.add()
	if p.wait(20 * time.Millisecond) {
		t.Fatal("did not wait for what is on its way")
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		p.done()
		time.Sleep(20 * time.Millisecond)
		p.done()
	}()
	if !p.wait(10 * time.Second) {
		t.Fatal("still waiting when nothing was on its way")
	}
	p.add()
	go func() {
		time.Sleep(20 * time.Millisecond)
		p.done()
	}()
	if !p.wait(10*time.Second) || !p.wait(time.Millisecond) {
		t.Fatal("the second time")
	}

	a, _ := newPairAgent(t)
	a.restoring.add()
	start := time.Now()
	go func() {
		time.Sleep(50 * time.Millisecond)
		a.restoring.done()
	}()
	a.CloseSession("test") // no session, no display: only the icons are waited for
	if time.Since(start) < 50*time.Millisecond {
		t.Error("CloseSession did not wait for the icons to go back")
	}

	// The display going idle, which begins the icons' putting back as it
	// ends (see idleDisplay): both are waited for.
	a.idling.add()
	start = time.Now()
	go func() {
		time.Sleep(30 * time.Millisecond)
		a.restoring.add()
		a.idling.done()
		time.Sleep(30 * time.Millisecond)
		a.restoring.done()
	}()
	a.CloseSession("test")
	if time.Since(start) < 60*time.Millisecond {
		t.Error("CloseSession did not wait for the display to go idle, and then for the icons")
	}
}
