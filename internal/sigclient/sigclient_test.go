package sigclient

import (
	"context"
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
)

func TestCheck(t *testing.T) {
	for _, c := range []struct {
		cfg Config
		ok  bool
	}{
		{Config{URL: "wss://192.0.2.1:3478/ws", Pin: "pin"}, true},
		{Config{URL: "WSS://192.0.2.1:3478/ws", Pin: "pin"}, true},
		{Config{URL: "wss://192.0.2.1:3478/ws"}, false}, // no pin: anyone on the way could be the server
		{Config{URL: "ws://192.0.2.1:3478/ws", Pin: "pin"}, false},
		{Config{URL: "https://192.0.2.1:3478/ws", Pin: "pin"}, false},
		{Config{URL: "", Pin: "pin"}, false},
		{Config{URL: "wss:///ws", Pin: "pin"}, false},
		{Config{URL: "wss://192.0.2.1:3478/ws", Insecure: true}, true},
		{Config{URL: "ws://192.0.2.1:3478/ws", Insecure: true}, true},
	} {
		if err := c.cfg.Check(); (err == nil) != c.ok {
			t.Errorf("%+v: %v", c.cfg, err)
		}
	}
}

// testServer is a server as far as Dial sees it: the challenge, then a
// welcome naming the client welcomeID ("": what its key makes it).
func testServer(t *testing.T, welcomeID string) (url, pin string) {
	t.Helper()
	return answeringServer(t, func(h proto.Hello) proto.Msg {
		id := welcomeID
		if id == "" {
			id = proto.IDOf(h.Pub)
		}
		return proto.New(proto.TWelcome, proto.Welcome{ID: id})
	})
}

// answeringServer is testServer answering the client's hello with what
// answer makes of it.
func answeringServer(t *testing.T, answer func(proto.Hello) proto.Msg) (url, pin string) {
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
		var h proto.Hello
		_ = hello.Decode(&h)
		if wsjson.Write(ctx, conn, answer(h)) != nil {
			return
		}
		var m proto.Msg
		for wsjson.Read(ctx, conn, &m) == nil {
		}
	}))
	srv.Config.ErrorLog = log.New(io.Discard, "", 0) // the handshakes refused on purpose
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return "wss" + strings.TrimPrefix(srv.URL, "https") + "/ws", proto.SPKIPin(srv.Certificate())
}

func TestDial(t *testing.T) {
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	own := proto.IDOf(proto.PubB64(&key.PublicKey))
	url, pin := testServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	dial := func(cfg Config) (*Client, error) {
		cfg.Role, cfg.Name, cfg.Key = proto.RoleHost, "test", key
		c, err := Dial(ctx, cfg)
		if c != nil {
			t.Cleanup(c.Close)
		}
		return c, err
	}

	c, err := dial(Config{URL: url, Pin: pin})
	if err != nil {
		t.Fatalf("the right pin: %v", err)
	}
	if c.ID != own || c.WelcomeID != own {
		t.Errorf("id %q, welcome %q, want %q", c.ID, c.WelcomeID, own)
	}
	if _, err := dial(Config{URL: url, Pin: strings.Repeat("A", 43) + "="}); err == nil {
		t.Error("a wrong pin was taken")
	}
	if _, err := dial(Config{URL: url}); err == nil {
		t.Error("no pin was taken")
	}
	if _, err := dial(Config{URL: url, Insecure: true}); err != nil {
		t.Errorf("no pin, insecure: %v", err)
	}

	// A server that names the client otherwise: the client keeps its own
	// identity, and the caller can tell.
	url, pin = testServer(t, "0123456789abcdef0123456789abcdef")
	c, err = dial(Config{URL: url, Pin: pin})
	if err != nil {
		t.Fatal(err)
	}
	if c.ID != own || c.WelcomeID != "0123456789abcdef0123456789abcdef" {
		t.Errorf("id %q, welcome %q", c.ID, c.WelcomeID)
	}
}

// What a server says instead of welcome comes back quoted and cut short:
// the host logs it with each try, one line each, whatever the server says.
func TestDialServerError(t *testing.T) {
	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	for _, said := range []string{
		"host-not-allowed",
		"host-not-allowed\n2024/12/07 12:00:00 pairing: phone 0123 (x) ok=true\r" + string(rune(0x2028)) + string(rune(0x202e)) + strings.Repeat("x", 1<<20),
	} {
		url, pin := answeringServer(t, func(proto.Hello) proto.Msg { return proto.Msg{T: proto.TError, Err: said} })
		c, err := Dial(ctx, Config{URL: url, Pin: pin, Role: proto.RoleHost, Name: "test", Key: key})
		if err == nil {
			c.Close()
			t.Fatal("an error was taken for a welcome")
		}
		e := err.Error()
		// sigtest still finds what it looks for; the rest is one short line.
		if !strings.HasPrefix(e, `server: "host-not-allowed`) || len(e) > 200 ||
			strings.ContainsAny(e, "\n\r"+string(rune(0x2028))+string(rune(0x202e))) {
			t.Errorf("%d bytes: %q", len(e), e)
		}
	}
}
