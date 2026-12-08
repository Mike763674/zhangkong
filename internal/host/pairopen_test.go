//go:build windows

package host

import (
	"context"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"palmdesk/internal/proto"
)

// pairServer plays the server's side of pair-opens: the i-th pair-open sent
// is answered with answers[i] ("" for the server taking the code, an error
// otherwise; past the end of answers there is no answer), in order, as Run
// hands what the server sends to handle.
type pairServer struct {
	a       *Agent
	answers []string
	out     chan proto.Msg
	mu      sync.Mutex
	sent    []string // the codes, in order
}

func newPairServer(t *testing.T, a *Agent, answers ...string) *pairServer {
	ps := &pairServer{a: a, answers: answers, out: make(chan proto.Msg, 16)}
	go func() {
		for m := range ps.out {
			a.handle(m)
		}
	}()
	t.Cleanup(func() { close(ps.out) })
	return ps
}

// send is sendPairOpen, with the server played by ps.
func (ps *pairServer) send(code string, ttl int, wait bool) (*pairOpen, error) {
	p := &pairOpen{code: code, at: time.Now()}
	if wait {
		p.answer = make(chan string, 1)
	}
	ps.a.mu.Lock()
	ps.a.pairOpens = append(ps.a.pairOpens, p)
	ps.a.mu.Unlock()
	ps.mu.Lock()
	i := len(ps.sent)
	ps.sent = append(ps.sent, code)
	ps.mu.Unlock()
	if i < len(ps.answers) {
		if ps.answers[i] == "" {
			ps.out <- proto.Msg{T: proto.TPairOpen}
		} else {
			ps.out <- proto.Msg{T: proto.TError, Err: ps.answers[i]}
		}
	}
	return p, nil
}

func newPairAgent(t *testing.T) (*Agent, *syncBuffer) {
	t.Helper()
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	var logged syncBuffer
	return &Agent{St: &Store{dir: t.TempDir(), Key: key}, Log: log.New(&logged, "", 0)}, &logged
}

func openCode(a *Agent) string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pairCode
}

func TestOpenPairingAnswers(t *testing.T) {
	was := pairAnswerWait
	pairAnswerWait = 300 * time.Millisecond
	defer func() { pairAnswerWait = was }()

	// The server takes the code.
	a, _ := newPairAgent(t)
	ps := newPairServer(t, a, "")
	code, _, warning, err := a.openPairing(ps.send)
	if err != nil || warning != "" || len(code) != pairDigits || openCode(a) != code {
		t.Fatalf("taken at once: %q, %q, %v (open: %q)", code, warning, err, openCode(a))
	}

	// Another PC has codes with these first digits: other codes are tried,
	// with other first digits.
	a, _ = newPairAgent(t)
	ps = newPairServer(t, a, "code-taken", "code-taken", "")
	code, _, warning, err = a.openPairing(ps.send)
	if err != nil || warning != "" || openCode(a) != code || len(ps.sent) != 3 || ps.sent[2] != code {
		t.Fatalf("after two codes taken: %q, %q, %v, sent %v", code, warning, err, ps.sent)
	}
	if r := []string{ps.sent[0][:pairRoute], ps.sent[1][:pairRoute], ps.sent[2][:pairRoute]}; r[0] == r[1] || r[0] == r[2] || r[1] == r[2] {
		t.Fatalf("the same first digits again: %v", ps.sent)
	}

	// Taken every time: no code, and none left open.
	a, _ = newPairAgent(t)
	ps = newPairServer(t, a, "code-taken", "code-taken", "code-taken", "code-taken", "")
	code, _, _, err = a.openPairing(ps.send)
	if err == nil || code != "" || openCode(a) != "" || len(ps.sent) != pairOpenTries {
		t.Fatalf("taken each time: %q, %v (open: %q), sent %v", code, err, openCode(a), ps.sent)
	}

	// No answer: the code stands, with a warning; an answer that comes
	// after all is nobody's, and a code the server did not take is closed.
	a, logged := newPairAgent(t)
	ps = newPairServer(t, a)
	code, _, warning, err = a.openPairing(ps.send)
	if err != nil || warning == "" || openCode(a) != code {
		t.Fatalf("no answer: %q, %q, %v", code, warning, err)
	}
	a.handle(proto.Msg{T: proto.TError, Err: "code-taken"})
	if openCode(a) != "" || !strings.Contains(logged.String(), "did not take the open code (code-taken)") {
		t.Fatalf("a code the server did not take after all: open %q, log %q", openCode(a), logged.String())
	}
}

// The answers go to the pair-opens in the order they went out: the answer
// to the code sent again after a reconnect is not taken for the answer to
// a new one.
func TestPairAnswersInOrder(t *testing.T) {
	was := pairAnswerWait
	pairAnswerWait = 2 * time.Second
	defer func() { pairAnswerWait = was }()

	a, logged := newPairAgent(t)
	ps := newPairServer(t, a, "code-taken", "")
	a.pairCode, a.pairUntil = "123456789", time.Now().Add(5*time.Minute)
	if _, err := ps.send("123456789", 300, false); err != nil { // as Run does after a reconnect
		t.Fatal(err)
	}
	code, _, warning, err := a.openPairing(ps.send)
	if err != nil || warning != "" || openCode(a) != code || code == "123456789" {
		t.Fatalf("%q, %q, %v (open: %q)", code, warning, err, openCode(a))
	}
	deadline := time.Now().Add(2 * time.Second)
	for !strings.Contains(logged.String(), "(code-taken)") && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(logged.String(), "(code-taken)") {
		t.Errorf("the old code's answer: %q", logged.String())
	}

	// An answer no pair-open waits for, and pair-opens that were never
	// answered (by a server that answers otherwise), are let go.
	a, _ = newPairAgent(t)
	a.pairAnswered("")
	a.pairOpens = []*pairOpen{{code: "1", at: time.Now().Add(-time.Minute), answer: make(chan string, 1)}}
	ps = newPairServer(t, a, "")
	if _, _, warning, err := a.openPairing(ps.send); err != nil || warning != "" {
		t.Fatalf("after a pair-open never answered: %q, %v", warning, err)
	}
	a.mu.Lock()
	left := len(a.pairOpens)
	a.mu.Unlock()
	if left != 0 {
		t.Errorf("%d pair-opens left", left)
	}
}

// The same over a connection to a server: the pair-opens go out on it, and
// its answers come back through serve. On a connection made again the open
// code goes out again, and is closed when the server does not take it.
func TestPairOpenOverTheConnection(t *testing.T) {
	a, logged := newPairAgent(t)
	fs := newFakeServer(t)
	c := fs.dial(t, a)
	a.mu.Lock()
	a.sig = c
	a.mu.Unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go a.serve(ctx, c)
	pairOpen := func() proto.PairOpen {
		t.Helper()
		var p proto.PairOpen
		if err := fs.next(t, proto.TPairOpen).Decode(&p); err != nil {
			t.Fatal(err)
		}
		return p
	}

	type opened struct {
		code, warning string
		err           error
	}
	res := make(chan opened, 1)
	go func() {
		code, _, warning, err := a.openPairing(a.sendPairOpen)
		res <- opened{code, warning, err}
	}()
	first := pairOpen()
	fs.toClient <- proto.Msg{T: proto.TError, Err: "code-taken"}
	second := pairOpen()
	if second.Code == first.Code || second.TTL != 600 {
		t.Fatalf("after %+v was taken: %+v", first, second)
	}
	fs.toClient <- proto.Msg{T: proto.TPairOpen}
	var r opened
	select {
	case r = <-res:
	case <-time.After(10 * time.Second):
		t.Fatal("OpenPairing did not return")
	}
	if r.err != nil || r.warning != "" || len(r.code) != pairDigits || r.code[:pairRoute] != second.Code || openCode(a) != r.code {
		t.Fatalf("%+v (open: %q)", r, openCode(a))
	}

	a.resendPairOpen()
	if again := pairOpen(); again.Code != second.Code || again.TTL < 590 || again.TTL > 600 {
		t.Errorf("sent again: %+v", again)
	}
	fs.toClient <- proto.Msg{T: proto.TError, Err: "code-taken"}
	waitLog(t, logged, "did not take the open code (code-taken)")
	if code := openCode(a); code != "" {
		t.Errorf("a code the server did not take is still open: %q", code)
	}
	a.resendPairOpen() // nothing open: nothing goes out
	select {
	case m := <-fs.fromClient:
		t.Errorf("sent with no code open: %+v", m)
	case <-time.After(300 * time.Millisecond):
	}
}

// Without a server the code is open all the same (it goes out on the next
// connection), as before.
func TestOpenPairingOffline(t *testing.T) {
	a, _ := newPairAgent(t)
	code, _, err := a.OpenPairing()
	if err == nil || len(code) != pairDigits || openCode(a) != code {
		t.Fatalf("%q, %v", code, err)
	}
	a.mu.Lock()
	n := len(a.pairOpens)
	a.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d pair-opens waiting without a connection", n)
	}
}
