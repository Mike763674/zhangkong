package main

import (
	"encoding/binary"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"
)

// Limits on TCP connections, so that neither one address nor a crowd of
// them can use up the server's file descriptors (8192 in the systemd unit)
// or memory (256 MB): for each kind of connection, in all and per address
// (see addrKey). An app or a PC uses one or two of a kind at a time.
const (
	// Connections that have not sent their first byte yet, which a client
	// sends at once (a TLS handshake, an HTTP request, a TURN request): each
	// costs a goroutine and a 4 KB buffer, for firstWait at most.
	maxNewConns, maxNewPerAddr = 2048, 8
	firstWait                  = 10 * time.Second

	// TURN clients' connections until the client has signed a request with
	// its credentials, which it does within its first second or two (see
	// turnConn): turnSignInWait after it connected at most, and no more than
	// turnSignInBytes sent (an allocation that is refused, asked for again
	// with the credentials, takes under a kilobyte). Strangers, who have no
	// credentials, get no further than this.
	maxTURNWaitConns, maxTURNWaitPerAddr = 512, 8
	turnSignInWait                       = 30 * time.Second
	turnSignInBytes                      = 4 << 10

	maxTLSConns, maxTLSPerAddr   = 512, 32 // signaling WebSockets, update downloads and publishing
	maxTURNConns, maxTURNPerAddr = 512, 32 // TURN clients that signed in
	maxHTTPConns, maxHTTPPerAddr = 128, 8  // first-install downloads (a browser opens 6 at most)

	// A TURN client refreshes its permissions every five minutes or so
	// and its allocation every ten, so only a connection that is dead or
	// was never meant for anything stays silent this long.
	turnIdle = 15 * time.Minute
	// A TURN client that takes this long to take in what the server sends
	// it is gone, or never reads.
	turnStall = time.Minute
	// A kept-alive HTTP connection with no next request.
	httpIdle = 90 * time.Second
	// A client of the HTTP servers that takes this long to take in what one
	// write to it holds is gone, or never reads (see stallConn).
	httpStall = time.Minute
	// A request's headers (an app's or a browser's are well under 4 KB;
	// Go's default would let each connection send a megabyte).
	maxHeaderBytes = 16 << 10
)

// http1 is what the HTTP servers speak: HTTP/1.1 alone, which every client
// of this server speaks (the apps' and PCs' WebSockets are HTTP/1.1 ones in
// any case). Over HTTP/2 one connection would carry up to 250 requests at
// once, each with its own buffers and maybe an open file, and buffer a
// megabyte of what its client sends: the limits here count connections.
func http1() *http.Protocols {
	p := new(http.Protocols)
	p.SetHTTP1(true)
	return p
}

type connKind int

const (
	kindNew      connKind = iota // first byte not there yet
	kindTLS                      // signaling and updates
	kindTURNWait                 // TURN, not signed in yet
	kindTURN                     // TURN, signed in
	kindHTTP                     // first-install downloads
	kinds
)

var (
	connLimit    = [kinds]int{maxNewConns, maxTLSConns, maxTURNWaitConns, maxTURNConns, maxHTTPConns}
	perAddrLimit = [kinds]int{maxNewPerAddr, maxTLSPerAddr, maxTURNWaitPerAddr, maxTURNPerAddr, maxHTTPPerAddr}
)

// connCounts counts the open TCP connections by kind, in all and per address.
type connCounts struct {
	mu      sync.Mutex
	total   [kinds]int
	byAddr  map[string]*[kinds]int
	refused int
	logged  time.Time
}

func newConnCounts() *connCounts { return &connCounts{byAddr: map[string]*[kinds]int{}} }

// take counts a new connection of kind k from addr; false when that would
// pass a limit.
func (cc *connCounts) take(addr string, k connKind) bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if !cc.room(addr, k) {
		cc.refuse(addr)
		return false
	}
	cc.add(addr, k, 1)
	return true
}

// move counts a connection from addr as kind to instead of from; false
// (and nothing changes) when that would pass a limit.
func (cc *connCounts) move(addr string, from, to connKind) bool {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	if !cc.room(addr, to) {
		cc.refuse(addr)
		return false
	}
	cc.add(addr, from, -1)
	cc.add(addr, to, 1)
	return true
}

// drop stops counting a connection.
func (cc *connCounts) drop(addr string, k connKind) {
	cc.mu.Lock()
	defer cc.mu.Unlock()
	cc.add(addr, k, -1)
}

func (cc *connCounts) room(addr string, k connKind) bool {
	n := cc.byAddr[addr]
	return cc.total[k] < connLimit[k] && (n == nil || n[k] < perAddrLimit[k])
}

func (cc *connCounts) add(addr string, k connKind, d int) {
	n := cc.byAddr[addr]
	if n == nil {
		n = new([kinds]int)
		cc.byAddr[addr] = n
	}
	n[k] += d
	cc.total[k] += d
	if *n == ([kinds]int{}) {
		delete(cc.byAddr, addr)
	}
}

// refuse notes a connection turned away, in the log at most once a minute.
func (cc *connCounts) refuse(addr string) {
	cc.refused++
	if now := time.Now(); now.Sub(cc.logged) >= time.Minute {
		log.Printf("connections over the limits: %d refused (the latest from %s)", cc.refused, addr)
		cc.refused, cc.logged = 0, now
	}
}

// countedConn is a connection counted in connCounts until it is closed.
type countedConn struct {
	net.Conn
	counts *connCounts
	addr   string
	mu     sync.Mutex
	kind   connKind
	closed bool
}

// become counts the connection as kind k from now on; false when that would
// pass a limit.
func (c *countedConn) become(k connKind) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.closed || !c.counts.move(c.addr, c.kind, k) {
		return false
	}
	c.kind = k
	return true
}

func (c *countedConn) Close() error {
	c.mu.Lock()
	if !c.closed {
		c.closed = true
		c.counts.drop(c.addr, c.kind)
	}
	c.mu.Unlock()
	return c.Conn.Close()
}

// stallConn is a connection of the HTTP servers' (signaling, updates,
// first-install downloads): each write to it has stall at most to go
// through, as each of a TURN connection's has (see turnConn.Write). The
// servers' own timeouts are for reading. Without one for writing, a client
// that asked for a download, or for answers to requests sent one after
// another, and took in none of it would hold the connection as long as it
// liked, with its goroutine and what the kernel buffers for it (which
// counts against the service's memory). A deadline for the whole of a
// response would cut off a large download on a slow link instead: here a
// client only has to take in what one write holds within stall (a download
// comes in writes of 32 KB, in TLS records of 16 KB). A deadline set on the
// connection is kept when it comes sooner: the TLS handshake's, and that of
// the last message of a TLS connection that is closing.
type stallConn struct {
	net.Conn
	stall time.Duration

	mu    sync.Mutex
	until time.Time // the write deadline set on the connection (zero: none)
}

func (c *stallConn) SetDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.until = t
	return c.Conn.SetDeadline(t)
}

func (c *stallConn) SetWriteDeadline(t time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.until = t
	return c.Conn.SetWriteDeadline(t)
}

func (c *stallConn) Write(b []byte) (int, error) {
	c.mu.Lock()
	until := time.Now().Add(c.stall)
	if !c.until.IsZero() && c.until.Before(until) {
		until = c.until
	}
	_ = c.Conn.SetWriteDeadline(until)
	c.mu.Unlock()
	return c.Conn.Write(b)
}

// turnConn is a TURN client's connection, on which pion sets no deadlines of
// its own. Until the client has signed a request with good credentials it is
// counted as kindTURNWait, and ends at signInBy or once it has sent more
// than turnSignInBytes; once it has (the TURN server says so, see
// turnConns.onAuth), it counts as kindTURN, and ends when the client has
// sent nothing for idle. Either way it ends when the client has not taken in
// what the server sends it within stall.
type turnConn struct {
	net.Conn
	counted     *countedConn
	conns       *turnConns
	key         string
	signInBy    time.Time
	idle, stall time.Duration
	in          atomic.Bool // signed in
	sent        int         // bytes the client sent before it signed in (pion's reading goroutine's own)
}

// How TURN over TCP frames its messages (RFC 8656 section 12.5): a STUN
// message, whose first two bits are 0, is a 20-byte header (bytes 2-3 the
// length of the rest, bytes 4-7 the magic cookie) and the rest; ChannelData,
// whose first two bytes are a channel number, 0x4000-0x7FFF, is a 4-byte
// header (bytes 2-3 the length of the data) and the data, padded to a
// multiple of four bytes.
const (
	stunHeader    = 20
	channelHeader = 4
	stunCookie    = 0x2112A442
)

var (
	errNotTURN      = errors.New("not a STUN or ChannelData message")
	errTURNTooLarge = errors.New("a TURN message larger than the TURN server takes")
	errNoSignIn     = errors.New("too much sent without signing in")
)

// Read gives pion's TURN server the client's next message, one whole message
// for each Read, and just what pion's framing (its STUNConn) takes for one.
// That framing calls itself once more for each Read that leaves its message
// incomplete, and the goroutine's stack grows with each such call: a client
// that sent a message of 64 KB a byte at a time would have it grow by eight
// megabytes, before any credentials are checked. Here the message is put
// together first, in pion's buffer (pion's own: len(b) is the most it takes
// in one message, and a longer one would make it end the connection).
func (c *turnConn) Read(b []byte) (int, error) {
	for {
		n, err := c.next(b)
		if n > 0 || err != nil {
			return n, err
		}
	}
}

// next reads the client's next message into b; 0 for one that is dropped.
func (c *turnConn) next(b []byte) (int, error) {
	if len(b) < stunHeader {
		return 0, io.ErrShortBuffer
	}
	until := c.signInBy
	if c.in.Load() {
		until = time.Now().Add(c.idle)
	}
	_ = c.Conn.SetReadDeadline(until)
	if _, err := io.ReadFull(c.Conn, b[:channelHeader]); err != nil {
		return 0, err
	}
	length := int(binary.BigEndian.Uint16(b[2:4]))
	var n int
	switch b[0] >> 6 {
	case 0: // STUN
		n = stunHeader + length
	case 1: // ChannelData
		n = channelHeader + (length+3)&^3
	default:
		return 0, errNotTURN
	}
	if n > len(b) {
		return 0, errTURNTooLarge
	}
	if !c.in.Load() {
		if c.sent += n; c.sent > turnSignInBytes {
			return 0, errNoSignIn
		}
	}
	if _, err := io.ReadFull(c.Conn, b[channelHeader:n]); err != nil {
		return 0, err
	}
	// pion's framing takes a message for STUN by its magic cookie alone,
	// and looks at nothing shorter than 9 bytes.
	cookie := n >= stunHeader && binary.BigEndian.Uint32(b[4:8]) == stunCookie
	switch {
	case b[0]>>6 == 0 && !cookie:
		return 0, errNotTURN // (pion would end the connection for it too)
	case b[0]>>6 == 1 && (cookie || n < 9):
		// ChannelData that pion's framing would take for more than it is,
		// which would leave it out of step with the stream: dropped, as
		// UDP may be. Nothing WebRTC relays looks like that, in practice:
		// its STUN, DTLS, RTP and RTCP packets are longer than 4 bytes, and
		// do not begin with the cookie (a STUN message has it after its
		// first 4 bytes).
		return 0, nil
	}
	return n, nil
}

func (c *turnConn) Write(b []byte) (int, error) {
	_ = c.Conn.SetWriteDeadline(time.Now().Add(c.stall))
	n, err := c.Conn.Write(b)
	if err != nil {
		// What is left of a stream with a message cut off in it is of no
		// use; closing it also ends pion's read of it, and the allocation.
		_ = c.Close()
	}
	return n, err
}

func (c *turnConn) Close() error {
	if c.conns != nil {
		c.conns.remove(c)
	}
	return c.Conn.Close()
}

// signedIn counts the connection with those of TURN clients that signed in,
// or ends it when there is no room among them.
func (c *turnConn) signedIn() {
	if c.in.CompareAndSwap(false, true) && !c.counted.become(kindTURN) {
		_ = c.Close()
	}
}

// turnConns are the open TURN connections, by their client's address: the
// TURN server names a connection by that.
type turnConns struct {
	mu sync.Mutex
	m  map[string]*turnConn
}

func newTurnConns() *turnConns { return &turnConns{m: map[string]*turnConn{}} }

// add makes c, counted as cc (kindTURNWait), a TURN client's connection,
// which has until signInBy to sign in.
func (t *turnConns) add(c net.Conn, cc *countedConn, signInBy time.Time) *turnConn {
	tc := &turnConn{Conn: c, counted: cc, conns: t, key: c.RemoteAddr().String(), signInBy: signInBy, idle: turnIdle, stall: turnStall}
	t.mu.Lock()
	t.m[tc.key] = tc
	t.mu.Unlock()
	return tc
}

func (t *turnConns) remove(tc *turnConn) {
	t.mu.Lock()
	if t.m[tc.key] == tc {
		delete(t.m, tc.key)
	}
	t.mu.Unlock()
}

// onAuth is the TURN server's EventHandler.OnAuth: ok says whether a request
// from src was signed with good credentials (the message's integrity checked
// with them, not just its user name known). The server calls it on the
// goroutine that reads src's connection.
func (t *turnConns) onAuth(src, _ net.Addr, _, _, _, _ string, ok bool) {
	if _, tcp := src.(*net.TCPAddr); !ok || !tcp {
		return // or a TURN client over UDP
	}
	t.mu.Lock()
	tc := t.m[src.String()]
	t.mu.Unlock()
	if tc != nil {
		tc.signedIn()
	}
}

// addrKey is what the per-address limits count by: the IPv4 address, or
// the IPv6 /48. One subscriber gets a /64 at least, and often a /56 or a /48
// (tunnel brokers give a /48 away): counted by /64, one of them alone would
// be a crowd. (Should other users of this server share a /48, they share its
// limits too.)
func addrKey(a net.Addr) string {
	var ip net.IP
	switch a := a.(type) {
	case *net.TCPAddr:
		ip = a.IP
	case *net.UDPAddr:
		ip = a.IP
	default:
		if host, _, err := net.SplitHostPort(a.String()); err == nil {
			ip = net.ParseIP(host)
		}
	}
	if ip == nil {
		return a.String()
	}
	return ipKey(ip)
}

// ipKey is addrKey for an IP address.
func ipKey(ip net.IP) string {
	if v4 := ip.To4(); v4 != nil {
		return v4.String()
	}
	return ip.Mask(net.CIDRMask(48, 128)).String()
}
