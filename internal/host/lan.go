//go:build windows

package host

import (
	"bufio"
	"crypto/ecdsa"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"palmdesk/internal/proto"
)

// LanPort is where the host takes phones directly on the local network.
//
// A phone at home connects straight to the PC instead of through the
// server, which saves several round trips to the server (each well over a
// tenth of a second) when a session starts. The messages are the same
// envelopes as through the server, one JSON object per line over TCP. Both
// sides prove who they are: the PC signs a fresh nonce, the phone signs its
// request over that nonce with its paired key, and every signal is signed
// end to end as always. From protocol 9 on the PC also signs what it says
// about the session (accept, reject, bye: see lanSigned), and the phone its
// bye: the nonce is the PC's own, and anyone may show the phone an old
// hello again, but not say these in the PC's name.
const LanPort = 47393

const (
	lanMaxConns   = 8
	lanPerMinute  = 30 // new connections per address
	lanHelloLimit = 64 << 10
	lanMsgLimit   = 1 << 20
	lanLogged     = 256 // addresses whose refusals are kept track of (see quiet)
)

type lanServer struct {
	ln   net.Listener
	addr string

	mu     sync.Mutex
	conns  int
	recent map[string][]time.Time
	logged map[string]time.Time // when a refused connection from an address was last logged
}

// hostOf is the IP address of addr, without the port.
func hostOf(addr net.Addr) string {
	if ta, ok := addr.(*net.TCPAddr); ok {
		return ta.IP.String()
	}
	return addr.String()
}

// admit limits how many connections the listener serves, overall and per
// address.
func (ls *lanServer) admit(addr net.Addr) bool {
	ip := hostOf(addr)
	ls.mu.Lock()
	defer ls.mu.Unlock()
	if ls.conns >= lanMaxConns {
		return false
	}
	now := time.Now()
	keep := ls.recent[ip][:0]
	for _, t := range ls.recent[ip] {
		if now.Sub(t) < time.Minute {
			keep = append(keep, t)
		}
	}
	if len(keep) >= lanPerMinute {
		ls.recent[ip] = keep
		return false
	}
	ls.recent[ip] = append(keep, now)
	ls.conns++
	return true
}

func (ls *lanServer) leave() {
	ls.mu.Lock()
	ls.conns--
	ls.mu.Unlock()
}

// quiet reports whether to leave a refused connection from ip out of the
// log: a line a minute for an address is enough, as anyone on the network
// may knock as often as admit lets them, and say anything. When more than
// lanLogged addresses knock in a minute, the others go unlogged.
func (ls *lanServer) quiet(ip string) bool {
	ls.mu.Lock()
	defer ls.mu.Unlock()
	now := time.Now()
	if t, ok := ls.logged[ip]; ok && now.Sub(t) < time.Minute {
		return true
	}
	if len(ls.logged) >= lanLogged {
		for k, t := range ls.logged {
			if now.Sub(t) >= time.Minute {
				delete(ls.logged, k)
			}
		}
		if len(ls.logged) >= lanLogged {
			return true
		}
	}
	ls.logged[ip] = now
	return false
}

// isDeviceID reports whether s is a device ID as proto.IDOf makes them:
// 32 lowercase hex digits.
func isDeviceID(s string) bool {
	if len(s) != 32 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// validSid reports whether s will do as a session's id: 8 to 64 letters,
// digits, '-' and '_' (a phone takes "p" and 24 hex digits). It goes into
// the log.
func validSid(s string) bool {
	if len(s) < 8 || len(s) > 64 {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

// maxPubLen is more than any phone's key takes (a P-256 key is 124
// characters of base64).
const maxPubLen = 256

// lanLink is one phone's connection.
type lanLink struct {
	c   net.Conn
	r   *bufio.Reader
	wmu sync.Mutex
}

func (l *lanLink) send(m proto.Msg) error {
	b, err := json.Marshal(m)
	if err != nil {
		return err
	}
	b = append(b, '\n')
	l.wmu.Lock()
	defer l.wmu.Unlock()
	_ = l.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err = l.c.Write(b)
	return err
}

func (l *lanLink) read(limit int) (proto.Msg, error) {
	var m proto.Msg
	var line []byte
	for {
		frag, err := l.r.ReadSlice('\n')
		line = append(line, frag...)
		if len(line) > limit {
			return m, errors.New("message too long")
		}
		if err == nil {
			break
		}
		if !errors.Is(err, bufio.ErrBufferFull) {
			return m, err
		}
	}
	return m, json.Unmarshal(line, &m)
}

type lanHello struct {
	ID    string `json:"id"`
	Nonce string `json:"nonce"`
	Sig   string `json:"sig"`
	// V is this PC's protocol (from 9 on; not signed). A phone goes by it
	// only to ask more of the PC: from 9 on it takes no accept, reject, bye
	// or error from it here without the PC's signature, and remembers that.
	V int `json:"v,omitempty"`
}

type lanConnect struct {
	Phone string `json:"phone"`
	Pub   string `json:"pub"`
	Name  string `json:"name"`
	Opts  string `json:"opts"` // the options as signed, a JSON string
	Sig   string `json:"sig"`
}

// hostID is this PC's identity.
func (a *Agent) hostID() string {
	return proto.IDOf(proto.PubB64(&a.St.Key.PublicKey))
}

// lanAddr is where phones on the local network reach this PC, if anywhere.
func (a *Agent) lanAddr() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.lan == nil {
		return ""
	}
	return a.lan.addr
}

// listenLAN serves phones on the local network at the given address of
// the PC's network interface (again when the address changes).
func (a *Agent) listenLAN(ip net.IP) {
	if ip == nil || ip.To4() == nil {
		return
	}
	addr := net.JoinHostPort(ip.String(), fmt.Sprint(LanPort))
	a.mu.Lock()
	old := a.lan
	if old != nil && old.addr == addr {
		a.mu.Unlock()
		return
	}
	a.lan = nil
	a.mu.Unlock()
	if old != nil {
		_ = old.ln.Close()
	}
	ln, err := net.Listen("tcp4", addr)
	if err != nil {
		a.Log.Printf("local network: %v", err)
		return
	}
	ls := &lanServer{ln: ln, addr: addr, recent: map[string][]time.Time{}, logged: map[string]time.Time{}}
	a.mu.Lock()
	a.lan = ls
	a.mu.Unlock()
	a.Log.Printf("local network: phones can connect directly at %s", addr)
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if !ls.admit(c.RemoteAddr()) {
				_ = c.Close()
				continue
			}
			go func() {
				defer ls.leave()
				a.lanConn(ls, c)
			}()
		}
	}()
}

// lanConn runs one phone's direct connection: the handshake, then the
// session's signaling until the phone goes away.
func (a *Agent) lanConn(ls *lanServer, c net.Conn) {
	defer c.Close()
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
		_ = tc.SetKeepAlive(true)
		_ = tc.SetKeepAlivePeriod(15 * time.Second)
	}
	l := &lanLink{c: c, r: bufio.NewReaderSize(c, 16<<10)}
	nb := make([]byte, 24)
	if _, err := rand.Read(nb); err != nil {
		return
	}
	nonce := base64.StdEncoding.EncodeToString(nb)
	id := a.hostID()
	sig, err := proto.Sign(a.St.Key, proto.LanHelloPayload(id, nonce))
	if err != nil || l.send(proto.New("lan-hello", lanHello{ID: id, Nonce: nonce, Sig: sig, V: ProtocolVersion})) != nil {
		return
	}
	// What this PC says about a session goes out signed (see lanSigned).
	out := func(m proto.Msg) error { return l.send(a.lanSigned(id, m)) }
	_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
	m, err := l.read(lanHelloLimit)
	if err != nil || m.T != proto.TConnect || !validSid(m.Sid) {
		return
	}
	// Anyone on the network may have sent this: what is not even the shape
	// of a phone's request is dropped without a line in the log.
	var r lanConnect
	if m.Decode(&r) != nil || !isDeviceID(r.Phone) || len(r.Pub) > maxPubLen {
		return
	}
	var pub *ecdsa.PublicKey
	var trusted bool
	if pub, trusted = a.St.PhonePub(r.Phone, r.Pub); !trusted {
		_ = out(proto.Msg{T: proto.TReject, Sid: m.Sid, Err: "not-paired"})
		if !ls.quiet(hostOf(c.RemoteAddr())) {
			a.Log.Printf("local network: rejected unpaired phone %s from %v", r.Phone, c.RemoteAddr())
		}
		return
	}
	if !proto.Verify(pub, proto.LanConnectPayload(id, nonce, m.Sid, r.Opts), r.Sig) {
		if !ls.quiet(hostOf(c.RemoteAddr())) {
			a.Log.Printf("local network: request with a bad signature from %v", c.RemoteAddr())
		}
		return
	}
	opts, signs, ok := lanOpts(r.Opts)
	if !ok {
		return
	}
	name := logSafe(r.Name, 64) // not signed: it goes into the log, and that is all
	_ = c.SetReadDeadline(time.Time{})
	a.mu.Lock()
	ice := a.ice
	a.mu.Unlock()
	s := a.startSession(m.Sid, r.Phone, name, pub, opts, ice, out, "lan")
	if signs {
		// A phone that says 9 signs its requests through the server too:
		// noted once this session is connected (see there).
		go a.markSignsWhenConnected(s, r.Phone)
	}
	for {
		m, err := l.read(lanMsgLimit)
		if err != nil {
			break
		}
		if m.Sid != s.sid {
			continue
		}
		switch m.T {
		case proto.TSignal:
			s.OnSignal(m)
		case proto.TBye:
			if !lanByeCounts(signs, pub, m) {
				a.refused("bye:"+s.sid, "session %s: a bye on the direct link without the phone's signature, ignored", s.sid)
				continue
			}
			if m.Err == "end" {
				s.CloseWith("ended on phone", 0)
			} else {
				s.CloseWith("phone left", displayGrace)
			}
			return
		}
	}
	// The link is gone: the app, its network, or only the link (a phone
	// that froze the app in the background).
	s.signalingLost("the phone's direct link")
}

// lanOpts reads the options of a request on the local network (signed with
// the request): what the session goes by, and whether the phone says
// protocol 9 or later (signs). Such a phone signs its bye on the link
// (lanByeCounts), and its requests through the server as well: it is noted
// as one that does once its session is connected (markSignsWhenConnected).
func lanOpts(raw string) (opts ConnectOpts, signs, ok bool) {
	if json.Unmarshal([]byte(raw), &opts) != nil {
		return ConnectOpts{}, false, false
	}
	opts = capModes(opts)
	return opts, opts.V >= 9, true
}

// lanByeCounts reports whether bye m on the local link ends its session.
// Anyone on the network can write into the link: from a phone that signs
// (signs, see lanOpts) only a bye with its signature (proto.ByePayload)
// counts, and from one before protocol 9 any, as always.
func lanByeCounts(signs bool, pub *ecdsa.PublicKey, m proto.Msg) bool {
	return !signs || proto.Verify(pub, proto.ByePayload(m.Sid, m.Err), signatureIn(m.D))
}
