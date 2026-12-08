package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/pion/transport/v5/vnet"
	"github.com/pion/turn/v5"

	"palmdesk/internal/proto"
	"palmdesk/internal/sigclient"
)

func TestAddrKey(t *testing.T) {
	tcp := func(s string) net.Addr { return &net.TCPAddr{IP: net.ParseIP(s), Port: 40000} }
	for _, c := range []struct {
		addr net.Addr
		want string
	}{
		{tcp("192.0.2.10"), "192.0.2.10"},
		{tcp("::ffff:192.0.2.10"), "192.0.2.10"},
		{tcp("2001:db8:1:2:3:4:5:6"), "2001:db8:1::"},
		{tcp("2001:db8:1:ffff::1"), "2001:db8:1::"}, // another /64 of the same /48
		{tcp("2001:db8:2::1"), "2001:db8:2::"},
		{&net.UDPAddr{IP: net.ParseIP("198.51.100.1"), Port: 1}, "198.51.100.1"},
	} {
		if got := addrKey(c.addr); got != c.want {
			t.Errorf("addrKey(%v) = %q, want %q", c.addr, got, c.want)
		}
	}
}

func TestConnCounts(t *testing.T) {
	cc := newConnCounts()
	const a = "192.0.2.1"
	for i := 0; i < maxNewPerAddr; i++ {
		if !cc.take(a, kindNew) {
			t.Fatalf("connection %d from one address refused", i)
		}
	}
	if cc.take(a, kindNew) {
		t.Fatal("one new connection too many from one address")
	}
	if !cc.take("192.0.2.2", kindNew) {
		t.Fatal("another address refused")
	}
	// Each kind has its own count, and its own limit per address.
	if !cc.move(a, kindNew, kindTURNWait) || !cc.take(a, kindNew) {
		t.Fatal("a connection that became TURN still counts as new")
	}
	for i := 1; i < maxTURNWaitPerAddr; i++ {
		if !cc.move(a, kindNew, kindTURNWait) || !cc.take(a, kindNew) {
			t.Fatalf("TURN connection %d refused", i)
		}
	}
	if cc.move(a, kindNew, kindTURNWait) {
		t.Fatal("one TURN connection too many waiting to sign in from one address")
	}
	if cc.byAddr[a][kindNew] != maxNewPerAddr || cc.byAddr[a][kindTURNWait] != maxTURNWaitPerAddr {
		t.Fatalf("counts after a refused move: %v", *cc.byAddr[a])
	}
	for i := 0; i < maxTURNWaitPerAddr; i++ {
		if !cc.move(a, kindTURNWait, kindTURN) {
			t.Fatalf("signed-in TURN connection %d refused", i)
		}
	}
	if cc.byAddr[a][kindTURNWait] != 0 || cc.byAddr[a][kindTURN] != maxTURNWaitPerAddr {
		t.Fatalf("counts after signing in: %v", *cc.byAddr[a])
	}

	// In all: no more than connLimit of a kind, whatever the addresses.
	cc = newConnCounts()
	for i := 0; i < maxHTTPConns; i++ {
		if !cc.take(fmt.Sprintf("198.51.%d.%d", i/200, i%200), kindHTTP) {
			t.Fatalf("connection %d refused", i)
		}
	}
	if cc.take("203.0.113.9", kindHTTP) {
		t.Fatal("one connection too many in all")
	}
	for i := 0; i < maxHTTPConns; i++ {
		cc.drop(fmt.Sprintf("198.51.%d.%d", i/200, i%200), kindHTTP)
	}
	if len(cc.byAddr) != 0 || cc.total != ([kinds]int{}) {
		t.Fatalf("counts left after every connection closed: %v %v", cc.byAddr, cc.total)
	}
}

// An address that cannot open more than a handful of connections of a kind
// takes many addresses to fill up the server.
func TestConnLimitsNeedManyAddresses(t *testing.T) {
	for k := connKind(0); k < kinds; k++ {
		if n := connLimit[k] / perAddrLimit[k]; n < 16 {
			t.Errorf("kind %d: %d addresses fill it up", k, n)
		}
	}
	if connLimit[kindNew] < 2048 || perAddrLimit[kindNew] > 8 {
		t.Errorf("new connections: %d in all, %d per address", connLimit[kindNew], perAddrLimit[kindNew])
	}
}

func TestCountedConnClose(t *testing.T) {
	cc := newConnCounts()
	a, b := net.Pipe()
	defer b.Close()
	if !cc.take("192.0.2.1", kindNew) {
		t.Fatal("refused")
	}
	c := &countedConn{Conn: a, counts: cc, addr: "192.0.2.1", kind: kindNew}
	if !c.become(kindTLS) {
		t.Fatal("become refused")
	}
	_ = c.Close()
	_ = c.Close()
	if c.become(kindTURN) {
		t.Fatal("a closed connection changed its kind")
	}
	if cc.total != ([kinds]int{}) || len(cc.byAddr) != 0 {
		t.Fatalf("counts after closing twice: %v %v", cc.total, cc.byAddr)
	}
}

// signedInConn is a TURN connection whose client has signed in.
func signedInConn(c net.Conn, idle, stall time.Duration) *turnConn {
	tc := &turnConn{Conn: c, idle: idle, stall: stall}
	tc.in.Store(true)
	return tc
}

// mtu is the buffer pion's TURN server reads a connection's messages into.
const mtu = 1600

// stunMsg is a STUN message of n bytes (a binding indication, which the TURN
// server does not answer).
func stunMsg(n int) []byte {
	b := make([]byte, n)
	binary.BigEndian.PutUint16(b[0:2], 0x0011)
	binary.BigEndian.PutUint16(b[2:4], uint16(n-stunHeader))
	binary.BigEndian.PutUint32(b[4:8], stunCookie)
	return b
}

// channelData is a ChannelData message with data, padded as on a stream.
func channelData(data []byte) []byte {
	b := make([]byte, channelHeader+(len(data)+3)&^3)
	binary.BigEndian.PutUint16(b[0:2], 0x4000)
	binary.BigEndian.PutUint16(b[2:4], uint16(len(data)))
	copy(b[channelHeader:], data)
	return b
}

// trickle writes b to w a byte at a time, until a write fails.
func trickle(w io.Writer, b []byte) {
	for i := range b {
		if _, err := w.Write(b[i : i+1]); err != nil {
			return
		}
	}
}

func TestTurnConnIdle(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := signedInConn(a, 50*time.Millisecond, time.Minute)
	hi := stunMsg(28)
	go func() { _, _ = b.Write(hi) }()
	buf := make([]byte, mtu)
	if n, err := c.Read(buf); err != nil || !bytes.Equal(buf[:n], hi) {
		t.Fatalf("read %x, %v", buf[:n], err)
	}
	t0 := time.Now()
	_, err := c.Read(buf)
	if !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("silent connection: %v, want a timeout", err)
	}
	if d := time.Since(t0); d > 5*time.Second {
		t.Fatalf("timed out after %v", d)
	}
}

// Until its client signs in, a TURN connection lasts until signInBy, however
// much the client sends.
func TestTurnConnSignInBy(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := &turnConn{Conn: a, signInBy: time.Now().Add(300 * time.Millisecond), idle: time.Minute, stall: time.Minute}
	go func() {
		for i := 0; i < 100; i++ {
			if _, err := b.Write(channelData([]byte("x-x-x-x-x"))); err != nil {
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	buf := make([]byte, mtu)
	t0 := time.Now()
	for {
		if _, err := c.Read(buf); err != nil {
			if !errors.Is(err, os.ErrDeadlineExceeded) {
				t.Fatalf("read: %v, want a timeout", err)
			}
			break
		}
		if time.Since(t0) > 5*time.Second {
			t.Fatal("a client that does not sign in keeps its connection")
		}
	}
}

// Each Read gives one whole message, however it came, and just what pion's
// framing takes for one: ChannelData that it would take for more is dropped.
func TestTurnConnMessages(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	c := signedInConn(a, time.Minute, time.Minute)
	withCookie := make([]byte, 20)
	binary.BigEndian.PutUint32(withCookie, stunCookie)
	big := bytes.Repeat([]byte{0xab}, 1500)
	var stream []byte
	var want [][]byte
	for _, m := range []struct {
		b    []byte
		kept bool
	}{
		{stunMsg(20), true},
		{channelData([]byte("hello")), true}, // padded to 12 bytes
		{channelData(nil), false},            // 4 bytes, and 8: pion looks at nothing shorter than 9
		{channelData([]byte("abc")), false},
		{channelData(withCookie), false}, // pion would take it for STUN
		{channelData(big), true},
		{stunMsg(mtu), true}, // as large as pion takes
		{channelData([]byte("bye..")), true},
	} {
		stream = append(stream, m.b...)
		if m.kept {
			want = append(want, m.b)
		}
	}
	go trickle(b, stream)
	buf := make([]byte, mtu)
	for i, w := range want {
		n, err := c.Read(buf)
		if err != nil || !bytes.Equal(buf[:n], w) {
			t.Fatalf("message %d: read %d bytes (%v), want %d", i, n, err, len(w))
		}
	}
}

// A message pion would not take ends the connection as soon as its header
// shows it, and so does a client sending more than turnSignInBytes without
// signing in.
func TestTurnConnRefuses(t *testing.T) {
	noCookie := stunMsg(40)
	noCookie[4] = 0
	signIn := make([]byte, 0, 2*turnSignInBytes)
	for len(signIn) <= turnSignInBytes {
		signIn = append(signIn, channelData(make([]byte, 96))...)
	}
	for _, c := range []struct {
		name     string
		sent     []byte
		signedIn bool
		err      error
		read     int // bytes of it read by then
	}{
		{"too large a ChannelData", []byte{0x40, 0, 0xff, 0xff, 1, 2, 3}, true, errTURNTooLarge, 4},
		{"too large a STUN message", []byte{0x00, 1, 0x06, 0x30, 1, 2, 3}, true, errTURNTooLarge, 4},
		{"neither STUN nor ChannelData", []byte{0x80, 0, 0, 8, 1, 2, 3, 4}, true, errNotTURN, 4},
		{"STUN without its cookie", noCookie, true, errNotTURN, len(noCookie)},
		{"too much before signing in", signIn, false, errNoSignIn, turnSignInBytes/100*100 + channelHeader},
		{"as much after signing in", signIn, true, io.EOF, len(signIn)},
	} {
		a, b := net.Pipe()
		tc := &turnConn{Conn: a, signInBy: time.Now().Add(time.Minute), idle: time.Minute, stall: time.Minute}
		tc.in.Store(c.signedIn)
		read := make(chan int, 1)
		go func() {
			n := 0
			for i := range c.sent {
				if _, err := b.Write(c.sent[i : i+1]); err != nil {
					break
				}
				n++
			}
			read <- n
			_ = b.Close()
		}()
		var err error
		for buf := make([]byte, mtu); err == nil; _, err = tc.Read(buf) {
		}
		_ = a.Close()
		if n := <-read; !errors.Is(err, c.err) || n != c.read {
			t.Errorf("%s: %v after %d bytes, want %v after %d", c.name, err, n, c.err, c.read)
		}
	}
}

// pion's framing calls itself once for each Read that leaves a message
// incomplete; with whole messages it does not.
func TestTurnConnOneReadAMessage(t *testing.T) {
	a, b := net.Pipe()
	defer a.Close()
	defer b.Close()
	sc := turn.NewSTUNConn(signedInConn(a, time.Minute, time.Minute))
	m := channelData(bytes.Repeat([]byte{7}, 1500))
	got := make(chan []byte, 1)
	go func() {
		buf := make([]byte, mtu)
		n, _, err := sc.ReadFrom(buf)
		if err != nil {
			n = 0
		}
		got <- buf[:n]
	}()
	trickle(b, m[:len(m)/2])
	if d := readFromDepth(t, "TestTurnConnOneReadAMessage.func"); d != 1 {
		t.Fatalf("pion's framing %d calls deep, halfway through a message sent a byte at a time", d)
	}
	trickle(b, m[len(m)/2:])
	if g := <-got; !bytes.Equal(g, m) {
		t.Fatalf("read %d bytes, want the message of %d", len(g), len(m))
	}
}

// readFromDepth is the most calls of pion's STUNConn.ReadFrom on the stack
// of a goroutine that reads a TURN connection, which runs the function
// named in.
func readFromDepth(t *testing.T, in string) int {
	t.Helper()
	buf := make([]byte, 16<<20)
	buf = buf[:runtime.Stack(buf, true)]
	most, found := 0, false
	for _, g := range strings.Split(string(buf), "\n\n") {
		if strings.Contains(g, in) {
			found = true
			if n := strings.Count(g, "(*STUNConn).ReadFrom("); n > most {
				most = n
			}
		}
	}
	if !found {
		t.Fatalf("no goroutine in %s", in)
	}
	return most
}

func TestTurnConnStall(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	const stall = 150 * time.Millisecond
	c := signedInConn(a, time.Minute, stall)
	// The client reads: writes go through, each in its own time.
	go func() {
		buf := make([]byte, 8)
		_, _ = io.ReadFull(b, buf)
	}()
	for i := 0; i < 2; i++ {
		if _, err := c.Write([]byte("data")); err != nil {
			t.Fatalf("write %d to a reading client: %v", i, err)
		}
		time.Sleep(stall + 50*time.Millisecond) // quiet for longer than stall between writes
	}
	// It stops reading: the write gives up, and the connection is closed.
	if _, err := c.Write([]byte("data")); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("write to a client that does not read: %v, want a timeout", err)
	}
	if _, err := c.Read(make([]byte, mtu)); !errors.Is(err, io.ErrClosedPipe) {
		t.Fatalf("read after a stalled write: %v, want the connection closed", err)
	}
}

// tcpPipe is one end of a pipe that says it comes over TCP from an address.
type tcpPipe struct {
	net.Conn
	from net.Addr
}

func (p tcpPipe) RemoteAddr() net.Addr { return p.from }

func testRouter(firstWait, signInWait time.Duration) *router {
	r := newRouter(&net.TCPAddr{IP: net.ParseIP("203.0.113.1"), Port: 3478})
	r.firstWait, r.signInWait = firstWait, signInWait
	return r
}

// dial opens a connection to r from an address, as r.serve takes one in; it
// returns the client's end, and the server's as counted.
func dial(t *testing.T, r *router, from *net.TCPAddr) (net.Conn, *countedConn) {
	t.Helper()
	client, server := net.Pipe()
	key := addrKey(from)
	if !r.counts.take(key, kindNew) {
		t.Fatalf("connection from %v refused", from)
	}
	cc := &countedConn{Conn: tcpPipe{server, from}, counts: r.counts, addr: key, kind: kindNew}
	go r.route(cc, time.Now())
	return client, cc
}

func from(port int) *net.TCPAddr { return &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: port} }

func kindOf(c *countedConn) (connKind, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.kind, c.closed
}

func counted(cc *connCounts, k connKind) int {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	return cc.total[k]
}

// settled says whether r counts no connection and knows no TURN connection.
func settled(r *router) bool {
	r.counts.mu.Lock()
	defer r.counts.mu.Unlock()
	r.turns.mu.Lock()
	defer r.turns.mu.Unlock()
	return r.counts.total == [kinds]int{} && len(r.counts.byAddr) == 0 && len(r.turns.m) == 0
}

// eventually waits a few seconds at most for cond.
func eventually(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for end := time.Now().Add(5 * time.Second); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(end) {
			t.Fatalf("%s: not within 5 s", what)
		}
	}
}

func TestRoute(t *testing.T) {
	r := testRouter(200*time.Millisecond, time.Minute)
	for i, c := range []struct {
		first byte
		to    *chanListener
		kind  connKind
	}{
		{0x16, r.tls, kindTLS},
		{'G', r.http, kindHTTP},
		{'H', r.http, kindHTTP},
		{0x00, r.turn, kindTURNWait}, // a STUN request
		{'P', r.turn, kindTURNWait},  // anything else
	} {
		client, cc := dial(t, r, from(40000+i))
		sent := []byte{c.first, 1, 2, 3}
		go func() { _, _ = client.Write(sent) }()
		var to *chanListener
		var conn net.Conn
		select {
		case conn = <-r.tls.ch:
			to = r.tls
		case conn = <-r.http.ch:
			to = r.http
		case conn = <-r.turn.ch:
			to = r.turn
		case <-time.After(5 * time.Second):
			t.Fatalf("first byte %#x: not routed", c.first)
		}
		var rd io.Reader = conn
		if tc, ok := conn.(*turnConn); ok {
			rd = tc.Conn // the stream as it came (turnConn reads whole TURN messages)
		}
		got := make([]byte, len(sent))
		if _, err := io.ReadFull(rd, got); err != nil || string(got) != string(sent) {
			t.Fatalf("first byte %#x: read %v, %v", c.first, got, err)
		}
		if k, _ := kindOf(cc); to != c.to || k != c.kind {
			t.Errorf("first byte %#x: routed as kind %d", c.first, k)
		}
		// Each with what limits its writes (see stallConn, turnConn).
		_, stalls := conn.(*stallConn)
		_, turns := conn.(*turnConn)
		if stalls == (c.kind == kindTURNWait) || turns != (c.kind == kindTURNWait) {
			t.Errorf("first byte %#x: handed on as %T", c.first, conn)
		}
		_ = conn.Close()
		_ = client.Close()
	}
	if !settled(r) {
		t.Fatal("closed connections still counted or known")
	}

	// A connection that sends nothing is closed after firstWait.
	client, _ := dial(t, r, from(41000))
	eventually(t, "silent connection closed", func() bool { return settled(r) })
	if _, err := client.Read(make([]byte, 1)); err == nil {
		t.Fatal("silent connection still open")
	}
}

// A client of the HTTP servers that stops taking in what it asked for (here
// a first-install download it read a few bytes of) loses the connection once
// a write to it has waited the router's stall, and its place among the
// counted connections with it. One that keeps taking it in has all of it,
// however much longer than that the whole takes.
func TestHTTPStall(t *testing.T) {
	r := testRouter(time.Second, time.Minute)
	r.stall = 400 * time.Millisecond
	dir := t.TempDir()
	token := strings.Repeat("5a", 16)
	apk := bytes.Repeat([]byte("apk."), 96<<10) // 384 KB, a dozen writes of ServeContent's
	if err := os.WriteFile(filepath.Join(dir, token+".apk"), apk, 0o644); err != nil {
		t.Fatal(err)
	}
	upd, err := newUpdates(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	go serveDownloads(r.http, dir, upd)
	t.Cleanup(func() { _ = r.http.Close() })
	get := func(c net.Conn) {
		go func() { _, _ = io.WriteString(c, "GET /dl/"+token+" HTTP/1.1\r\nHost: test\r\n\r\n") }()
	}

	client, cc := dial(t, r, from(46000))
	defer client.Close()
	get(client)
	if _, err := io.ReadFull(client, make([]byte, 100)); err != nil {
		t.Fatalf("no answer: %v", err)
	}
	eventually(t, "the stalled download's connection closed", func() bool {
		_, closed := kindOf(cc)
		return closed
	})
	eventually(t, "the connection no longer counted", func() bool { return settled(r) })

	client, _ = dial(t, r, from(46001))
	defer client.Close()
	get(client)
	t0 := time.Now()
	resp, err := http.ReadResponse(bufio.NewReader(client), nil)
	if err != nil {
		t.Fatalf("no answer: %v", err)
	}
	var got []byte
	buf := make([]byte, 32<<10)
	for err == nil {
		time.Sleep(r.stall / 4)
		var n int
		n, err = io.ReadFull(resp.Body, buf)
		got = append(got, buf[:n]...)
	}
	if !bytes.Equal(got, apk) {
		t.Fatalf("read %d bytes of the download's %d (%v)", len(got), len(apk), err)
	}
	if d := time.Since(t0); d < 2*r.stall {
		t.Fatalf("took the whole download in %v: too fast to show anything", d)
	}
}

// The TLS server as the server runs it, on the router's connections: a
// signaling WebSocket goes on through quiet spells longer than the stall
// (each write has the stall, not the connection), while a client that stops
// taking in an update download loses that connection.
func TestTLSStall(t *testing.T) {
	r := testRouter(time.Second, time.Minute)
	r.stall = 300 * time.Millisecond
	cert, pin, err := loadOrCreateCert(t.TempDir(), "203.0.113.1")
	if err != nil {
		t.Fatal(err)
	}
	upd, err := newUpdates(t.TempDir(), "")
	if err != nil {
		t.Fatal(err)
	}
	sha := strings.Repeat("c3", 32)
	if err := os.WriteFile(filepath.Join(upd.dir, "files", sha), bytes.Repeat([]byte("core"), 96<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	h := testHub(false, hostA)
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", h.serveWS)
	upd.register(mux)
	srv := newTLSServer(mux, cert)
	go func() { _ = srv.ServeTLS(r.tls, "", "") }()
	t.Cleanup(func() { _ = srv.Close() })

	key, err := proto.NewKey()
	if err != nil {
		t.Fatal(err)
	}
	wsConn, _ := dial(t, r, from(47000))
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	phone, err := sigclient.Dial(ctx, sigclient.Config{
		URL: "wss://palmdesk/ws", Pin: pin, Role: proto.RolePhone, Name: "test", Key: key,
		Dial: func(context.Context, string, string) (net.Conn, error) { return wsConn, nil },
	})
	if err != nil {
		t.Fatalf("signing in: %v", err)
	}
	defer phone.Close()
	status := func(what string) {
		t.Helper()
		if err := phone.Send(proto.New(proto.TStatus, proto.Status{HostIDs: []string{hostA}})); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		select {
		case m := <-phone.Messages():
			if m.T != proto.TStatus {
				t.Fatalf("%s: got %s, want status", what, m.T)
			}
		case <-phone.Done():
			t.Fatalf("%s: connection lost: %v", what, phone.Err())
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: no answer", what)
		}
	}
	time.Sleep(3 * r.stall)
	status("after a quiet spell")

	conn, cc := dial(t, r, from(47001))
	defer conn.Close()
	dl := tls.Client(conn, &tls.Config{InsecureSkipVerify: true}) // (the test server's own certificate)
	go func() { _, _ = io.WriteString(dl, "GET /update/file/"+sha+" HTTP/1.1\r\nHost: palmdesk\r\n\r\n") }()
	if _, err := io.ReadFull(dl, make([]byte, 100)); err != nil {
		t.Fatalf("no answer: %v", err)
	}
	eventually(t, "the stalled download's connection closed", func() bool {
		_, closed := kindOf(cc)
		return closed
	})
	if n := counted(r.counts, kindTLS); n != 1 {
		t.Fatalf("%d TLS connections counted, want the WebSocket's alone", n)
	}
	time.Sleep(3 * r.stall)
	status("after the download's connection was dropped")
}

// What a write may wait is the stall, or less when a deadline set on the
// connection comes sooner (the TLS handshake's, a closing TLS connection's).
func TestStallConnDeadlines(t *testing.T) {
	a, b := net.Pipe()
	defer b.Close()
	c := &stallConn{Conn: a, stall: 10 * time.Second}
	timesOut := func(what string) {
		t.Helper()
		t0 := time.Now()
		if _, err := c.Write([]byte("x")); !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatalf("%s: write to a client that does not read: %v, want a timeout", what, err)
		}
		if d := time.Since(t0); d > 5*time.Second {
			t.Fatalf("%s: write gave up after %v", what, d)
		}
	}
	_ = c.SetWriteDeadline(time.Now().Add(100 * time.Millisecond))
	timesOut("a write deadline sooner than the stall")
	_ = c.SetWriteDeadline(time.Time{})
	_ = c.SetDeadline(time.Now().Add(100 * time.Millisecond))
	timesOut("a deadline sooner than the stall")
	// With none set, the stall is what a write may wait; one set later
	// than that does not let it wait longer.
	c.stall = 100 * time.Millisecond
	_ = c.SetWriteDeadline(time.Time{})
	timesOut("no deadline")
	_ = c.SetWriteDeadline(time.Now().Add(10 * time.Second))
	timesOut("a deadline later than the stall")
	// A client that reads has what is written.
	go func() { _, _ = io.ReadFull(b, make([]byte, 4)) }()
	if _, err := c.Write([]byte("data")); err != nil {
		t.Fatalf("write to a reading client: %v", err)
	}
}

// fakeRelays hands out relays that lead nowhere, so a TURN server can make
// allocations without a socket. What is relayed goes to relayed, when it is
// not nil.
type fakeRelays struct {
	relayed chan []byte
}

func (fakeRelays) Validate() error { return nil }

func (f fakeRelays) AllocatePacketConn(turn.AllocateListenerConfig) (net.PacketConn, net.Addr, error) {
	a := &net.UDPAddr{IP: net.ParseIP("203.0.113.1"), Port: 49160}
	return &nowhere{addr: a, done: make(chan struct{}), relayed: f.relayed}, a, nil
}

func (fakeRelays) AllocateListener(turn.AllocateListenerConfig) (net.Listener, net.Addr, error) {
	return nil, nil, errNoTCPRelays
}

func (fakeRelays) AllocateConn(turn.AllocateConnConfig) (net.Conn, error) {
	return nil, errNoTCPRelays
}

type nowhere struct {
	addr    net.Addr
	once    sync.Once
	done    chan struct{}
	relayed chan []byte
}

func (p *nowhere) ReadFrom([]byte) (int, net.Addr, error) {
	<-p.done
	return 0, nil, net.ErrClosed
}

func (p *nowhere) WriteTo(b []byte, _ net.Addr) (int, error) {
	if p.relayed != nil {
		select {
		case p.relayed <- append([]byte(nil), b...):
		default:
		}
	}
	return len(b), nil
}

func (p *nowhere) Close() error                     { p.once.Do(func() { close(p.done) }); return nil }
func (p *nowhere) LocalAddr() net.Addr              { return p.addr }
func (p *nowhere) SetDeadline(time.Time) error      { return nil }
func (p *nowhere) SetReadDeadline(time.Time) error  { return nil }
func (p *nowhere) SetWriteDeadline(time.Time) error { return nil }

// turnServer runs pion's TURN server on r's TURN connections, as the server
// runs it (in memory), with relays that lead nowhere (see fakeRelays).
func turnServer(t *testing.T, h *hub, r *router, relayed chan []byte) {
	t.Helper()
	ts, err := turn.NewServer(turn.ServerConfig{
		Realm:           realm,
		AuthHandler:     h.turnAuth,
		EventHandler:    turn.EventHandler{OnAuth: r.turns.onAuth},
		ListenerConfigs: []turn.ListenerConfig{{Listener: r.turn, RelayAddressGenerator: udpRelays{RelayAddressGenerator: fakeRelays{relayed}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ts.Close() })
}

// turnAllocate has a TURN client allocate a relay over conn.
func turnAllocate(t *testing.T, conn net.Conn, user, password string) (net.PacketConn, error) {
	t.Helper()
	vn, err := vnet.NewNet(&vnet.NetConfig{})
	if err != nil {
		t.Fatal(err)
	}
	cl, err := turn.NewClient(&turn.ClientConfig{
		TURNServerAddr: "203.0.113.1:3478",
		Username:       user,
		Password:       password,
		Realm:          realm,
		Conn:           turn.NewSTUNConn(conn),
		Net:            vn,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cl.Close)
	if err := cl.Listen(); err != nil {
		t.Fatal(err)
	}
	relay, err := cl.Allocate()
	if err == nil {
		t.Cleanup(func() { _ = relay.Close() })
	}
	return relay, err
}

// A TURN client over TCP that signs in with good credentials keeps its
// connection, counted with the signed-in ones; one that does not loses it
// once its time to sign in is up. Through pion's TURN server, as the server
// runs it (in memory).
func TestTURNSignIn(t *testing.T) {
	h := testHub(false, hostA)
	const signInWait = 500 * time.Millisecond
	r := testRouter(time.Second, signInWait)
	turnServer(t, h, r, nil)
	user := turnUser(h.iceFor(hostA, ""))

	allocate := func(port int, password string) (net.Conn, *countedConn, error) {
		t.Helper()
		conn, cc := dial(t, r, from(port))
		_, err := turnAllocate(t, conn, user, password)
		return conn, cc, err
	}

	opened := time.Now()
	good, cc, err := allocate(42000, h.turnPassword(user))
	if err != nil {
		t.Fatalf("allocation with good credentials: %v", err)
	}
	if k, closed := kindOf(cc); k != kindTURN || closed {
		t.Fatalf("signed-in connection: kind %d, closed %v", k, closed)
	}
	if n, w := counted(r.counts, kindTURN), counted(r.counts, kindTURNWait); n != 1 || w != 0 {
		t.Fatalf("%d TURN connections signed in, %d waiting; want 1 and 0", n, w)
	}

	bad, badCC, err := allocate(42001, "wrong")
	if err == nil {
		t.Fatal("allocation with a wrong password")
	}
	if k, _ := kindOf(badCC); k != kindTURNWait {
		t.Fatalf("connection that did not sign in: kind %d", k)
	}
	eventually(t, "the connection that did not sign in closed", func() bool {
		_, closed := kindOf(badCC)
		return closed
	})
	_ = bad.Close()

	// Well past its time to sign in, the signed-in one is still open.
	time.Sleep(time.Until(opened.Add(signInWait + 300*time.Millisecond)))
	if _, closed := kindOf(cc); closed {
		t.Fatal("the signed-in connection was closed")
	}
	_ = good.Close()
	eventually(t, "every connection closed and forgotten", func() bool { return settled(r) })
}

// channelDataSpy counts the ChannelData messages a TURN client writes.
type channelDataSpy struct {
	net.Conn
	n atomic.Int32
}

func (s *channelDataSpy) Write(b []byte) (int, error) {
	if len(b) > 0 && b[0]>>6 == 1 {
		s.n.Add(1)
	}
	return s.Conn.Write(b)
}

// What a TURN client relays, in Send indications and, once it has bound a
// channel, in ChannelData (padded on a stream), reaches the relay whole and
// in order: through turnConn's framing and pion's, as the server runs them.
func TestTURNRelay(t *testing.T) {
	h := testHub(false, hostA)
	r := testRouter(time.Second, time.Minute)
	relayed := make(chan []byte, 100)
	turnServer(t, h, r, relayed)
	user := turnUser(h.iceFor(hostA, ""))
	conn, _ := dial(t, r, from(44000))
	defer conn.Close()
	spy := &channelDataSpy{Conn: conn}
	relay, err := turnAllocate(t, spy, user, h.turnPassword(user))
	if err != nil {
		t.Fatalf("allocation: %v", err)
	}
	packet := func(i int) []byte { return bytes.Repeat([]byte{byte(i + 1)}, 5+37*i) } // 5 to 1448 bytes, each padding
	peer := &net.UDPAddr{IP: net.ParseIP("198.51.100.20"), Port: 5000}
	const packets = 40
	for i := 0; i < packets; i++ {
		if _, err := relay.WriteTo(packet(i), peer); err != nil {
			t.Fatalf("packet %d: %v", i, err)
		}
		time.Sleep(5 * time.Millisecond)
	}
	for i := 0; i < packets; i++ {
		select {
		case got := <-relayed:
			if !bytes.Equal(got, packet(i)) {
				t.Fatalf("relayed %d bytes of %x, want packet %d", len(got), got[0], i)
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("packet %d not relayed", i)
		}
	}
	if spy.n.Load() == 0 {
		t.Fatal("the client sent no ChannelData")
	}
}

// A TURN client that sends a message a byte at a time has it read as one,
// and one that announces a message larger than the TURN server takes, or
// sends more than turnSignInBytes without signing in, loses its connection
// there and then. Through pion's TURN server, as the server runs it.
func TestTURNTrickle(t *testing.T) {
	h := testHub(false, hostA)
	r := testRouter(time.Second, time.Minute)
	turnServer(t, h, r, nil)
	isClosed := func(cc *countedConn) func() bool {
		return func() bool { _, closed := kindOf(cc); return closed }
	}

	conn, cc := dial(t, r, from(45000))
	defer conn.Close()
	m := channelData(bytes.Repeat([]byte{1}, 1500))
	trickle(conn, m[:len(m)/2])
	if d := readFromDepth(t, "readListener"); d != 1 {
		t.Fatalf("pion's framing %d calls deep, halfway through a message sent a byte at a time", d)
	}
	trickle(conn, m[len(m)/2:])
	trickle(conn, []byte{0x40, 0x00, 0xff, 0xff}) // 64 KB to come
	eventually(t, "the connection with too large a message closed", isClosed(cc))
	if _, err := conn.Write([]byte{0}); err == nil {
		t.Fatal("the connection with too large a message is still open")
	}

	conn, cc = dial(t, r, from(45001))
	defer conn.Close()
	m = channelData(make([]byte, 96))
	for sent := len(m); sent <= turnSignInBytes; sent += len(m) {
		if _, err := conn.Write(m); err != nil {
			t.Fatalf("connection closed after %d bytes", sent-len(m))
		}
	}
	if isClosed(cc)() {
		t.Fatal("connection closed before it had sent turnSignInBytes")
	}
	_, _ = conn.Write(m)
	eventually(t, "the connection that sent too much without signing in closed", isClosed(cc))
	eventually(t, "every connection closed and forgotten", func() bool { return settled(r) })
}
