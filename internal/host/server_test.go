//go:build windows

package host

import (
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"

	"palmdesk/internal/proto"
	"palmdesk/internal/sigclient"
)

func TestReconnectWaits(t *testing.T) {
	for _, d := range []time.Duration{time.Second, 8 * time.Second, 30 * time.Second} {
		for i := 0; i < 100; i++ {
			if w := withJitter(d); w < d || w > d+d/2 {
				t.Fatalf("withJitter(%v) = %v", d, w)
			}
		}
	}
	if !sleepCtx(context.Background(), time.Millisecond) {
		t.Error("a wait that ran out says the host stops")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if sleepCtx(ctx, time.Minute) || time.Since(start) > 10*time.Second {
		t.Error("a wait goes on while the host stops")
	}
}

// fakeServer stands in for the server, on this machine only: after the
// handshake it sends the client what goes into toClient, and puts what the
// client sends into fromClient. Closing hangUp ends the connection.
type fakeServer struct {
	url, pin   string
	toClient   chan proto.Msg
	fromClient chan proto.Msg
	hangUp     chan struct{}
}

func newFakeServer(t *testing.T) *fakeServer {
	t.Helper()
	fs := &fakeServer{toClient: make(chan proto.Msg, 16), fromClient: make(chan proto.Msg, 16), hangUp: make(chan struct{})}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		var hello, auth proto.Msg
		if wsjson.Write(ctx, conn, proto.New(proto.TChallenge, proto.Challenge{Nonce: "n"})) != nil ||
			wsjson.Read(ctx, conn, &hello) != nil || wsjson.Read(ctx, conn, &auth) != nil {
			return
		}
		var h proto.Hello
		_ = hello.Decode(&h)
		if wsjson.Write(ctx, conn, proto.New(proto.TWelcome, proto.Welcome{ID: proto.IDOf(h.Pub)})) != nil {
			return
		}
		gone := make(chan struct{})
		go func() {
			defer close(gone)
			for {
				var m proto.Msg
				if wsjson.Read(ctx, conn, &m) != nil {
					return
				}
				select {
				case fs.fromClient <- m:
				default: // nobody listens: the test does not care
				}
			}
		}()
		for {
			select {
			case m := <-fs.toClient:
				if wsjson.Write(ctx, conn, m) != nil {
					return
				}
			case <-fs.hangUp:
				return
			case <-gone:
				return
			}
		}
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	fs.url, fs.pin = "wss"+strings.TrimPrefix(srv.URL, "https")+"/ws", proto.SPKIPin(srv.Certificate())
	return fs
}

// refusingServer stands in for a server that refuses a PC once it has
// proved its key, saying word (what the server says to a PC its list of
// PCs leaves out is "host-not-allowed"), on this machine only. It returns
// what Run would dial it with.
func refusingServer(t *testing.T, word string) (url, pin string) {
	t.Helper()
	srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, nil)
		if err != nil {
			return
		}
		defer conn.CloseNow()
		ctx := r.Context()
		var hello, auth proto.Msg
		if wsjson.Write(ctx, conn, proto.New(proto.TChallenge, proto.Challenge{Nonce: "n"})) != nil ||
			wsjson.Read(ctx, conn, &hello) != nil || wsjson.Read(ctx, conn, &auth) != nil {
			return
		}
		_ = wsjson.Write(ctx, conn, proto.Msg{T: proto.TError, Err: word})
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0)
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws", proto.SPKIPin(srv.Certificate())
}

// A server whose list of PCs leaves this one out refuses it at each try,
// with words that do not name it: the log says once a run what to do, with
// the id to put on the list.
func TestRefusedByServer(t *testing.T) {
	refused := func(a *Agent, word string) error {
		t.Helper()
		url, pin := refusingServer(t, word)
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		c, err := sigclient.Dial(ctx, sigclient.Config{URL: url, Pin: pin, Role: proto.RoleHost, Name: "test", Key: a.St.Key})
		if err == nil {
			c.Close()
			t.Fatal("the server let the PC in")
		}
		return err
	}
	a, logged := newPairAgent(t)
	err := refused(a, "host-not-allowed")
	if !notAllowed(err) {
		t.Fatalf("the refusal not seen for what it is: %v", err)
	}
	for i := 0; i < 3; i++ { // each try
		a.refusedByServer(err)
	}
	if got := logged.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "id "+a.hostID()+" ") || !strings.Contains(got, "hosts") {
		t.Fatalf("log %q", got)
	}

	// Anything else the server says, or no server, is not that.
	b, logged := newPairAgent(t)
	for _, err := range []error{
		refused(b, "unsupported version 3"),
		refused(b, "host-not-allowed, or not"),
		errors.New("dial tcp: connection refused"),
		nil,
	} {
		if notAllowed(err) {
			t.Errorf("%v taken for the server's refusal of this PC", err)
		}
		b.refusedByServer(err)
	}
	if got := logged.String(); got != "" {
		t.Fatalf("log %q", got)
	}
}

// dial connects a's key to fs, as Run does.
func (fs *fakeServer) dial(t *testing.T, a *Agent) *sigclient.Client {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	c, err := sigclient.Dial(ctx, sigclient.Config{URL: fs.url, Pin: fs.pin, Role: proto.RoleHost, Name: "test", Key: a.St.Key})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

// next is the next message the client sent of type typ.
func (fs *fakeServer) next(t *testing.T, typ string) proto.Msg {
	t.Helper()
	timeout := time.After(10 * time.Second)
	for {
		select {
		case m := <-fs.fromClient:
			if m.T == typ {
				return m
			}
		case <-timeout:
			t.Fatalf("no %s from the client", typ)
		}
	}
}

// waitLog waits until the log has a line with s in it.
func waitLog(t *testing.T, logged *syncBuffer, s string) {
	t.Helper()
	for deadline := time.Now().Add(10 * time.Second); !strings.Contains(logged.String(), s); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("no %q in the log: %q", s, logged.String())
		}
	}
}

// What the server sends is handled until the host stops, which closes the
// connection; a session id unlike the ones phones make is nobody's (it
// would go into the log).
func TestServeUntilTheHostStops(t *testing.T) {
	a, logged := newPairAgent(t)
	fs := newFakeServer(t)
	c := fs.dial(t, a)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	stopped := make(chan bool, 1)
	go func() { stopped <- a.serve(ctx, c) }()

	fs.toClient <- proto.Msg{T: proto.TError, Sid: "p0123\n2024/12/07 12:00:00 pairing: forged", Err: "dropped"}
	fs.toClient <- proto.Msg{T: proto.TError, Sid: "p0123456789abcdef01234567", Err: "kept"}
	waitLog(t, logged, "server error: kept")
	if strings.Contains(logged.String(), "dropped") {
		t.Errorf("a message with a forged session id was handled: %q", logged.String())
	}

	cancel()
	select {
	case s := <-stopped:
		if !s {
			t.Error("serve did not say that the host stops")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve went on after the host stopped")
	}
	select {
	case <-c.Done():
	case <-time.After(10 * time.Second):
		t.Error("the connection was left open")
	}
}

func TestServeUntilTheConnectionEnds(t *testing.T) {
	a, _ := newPairAgent(t)
	fs := newFakeServer(t)
	c := fs.dial(t, a)
	stopped := make(chan bool, 1)
	go func() { stopped <- a.serve(context.Background(), c) }()
	close(fs.hangUp)
	select {
	case s := <-stopped:
		if s {
			t.Error("serve said that the host stops")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("serve went on after the connection ended")
	}
}
