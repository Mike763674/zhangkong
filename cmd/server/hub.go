package main

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"net"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	"github.com/pion/turn/v5"

	"palmdesk/internal/proto"
)

// What one client may send and have queued. An app or a PC needs a fraction
// of each: a session starts with a connect, an answer and a dozen or two ICE
// candidates, and an SDP is 5-15 KB.
const (
	readLimit = 64 << 10 // one message
	queueLen  = 64       // messages waiting for a client's connection
	// Bytes of them (see size): a client that leaves this much unread is
	// gone or does not read (see client.send). With at most maxTLSConns
	// clients, their queues hold 64 MB at most.
	maxQueued       = 128 << 10
	msgRate         = 20 // messages a second, after a burst of msgBurst
	msgBurst        = 50
	askRate         = 1 // connects and unpairs a second (each makes the PC work and log), after a burst of askBurst
	askBurst        = 5
	addrAskRate     = 1 // and from one address (see addrKey), on all its connections: a phone's key costs nothing
	addrAskBurst    = 10
	maxOpts         = 4 << 10 // a connect's options for the PC
	maxToken        = 512     // a pairing message (x, y, mac) or an unpair signature
	maxName         = 64      // characters of a device's name
	maxOpenConnects = 4       // connects of one phone connection its PC has not accepted yet
	maxAddrSessions = 64      // sessions whose connect came from one address (see addrKey), accepted or not
	maxHostSessions = 64      // sessions one PC has accepted (see trimAccepted)
	maxSessions     = 4096    // sessions the server keeps, in all
	maxStatusIDs    = 32      // PCs one status request asks about
)

// How long the server remembers sessions and pairings.
const (
	sessionAwayFor = 15 * time.Minute // a session one side's connection left (since protocol 7 it goes on without it)
	connectWaitFor = 2 * time.Minute  // a connect the PC has not accepted
	sessionMaxAge  = 24 * time.Hour
	pairWaitFor    = 2 * time.Minute // a pairing in progress, from its latest message
	pairKeepFor    = time.Minute     // the PC's last word on a pairing, for a phone that reconnects
	pairWordAfter  = 2 * time.Second // after a phone's new connection registered, before that word goes to it (see resendWords)
)

type client struct {
	id, role, name, pub string
	addr                string // where it connects from, as the per-address limits count (addrKey)
	seq                 uint64 // order of registration (hub.mu)
	out                 chan proto.Msg
	queued              atomic.Int64 // bytes of the messages in out, and of the one being written (see size)
	done                chan struct{}
	closeOnce           sync.Once

	// The connection's reader's own (see hub.handle).
	msgs, asks bucket
	noisy      bool
}

func newClient(id, role, name, pub, addr string) *client {
	return &client{id: id, role: role, name: name, pub: pub, addr: addr, out: make(chan proto.Msg, queueLen), done: make(chan struct{})}
}

// size is about what m takes up while it waits to be written.
func size(m proto.Msg) int64 {
	return int64(len(m.T) + len(m.Sid) + len(m.From) + len(m.To) + len(m.D) + len(m.Err))
}

// send queues m for c's connection. A client that leaves queueLen messages
// or maxQueued bytes unread is a slow consumer: the connection is dropped
// rather than the hub blocked, or the server's memory filled with what it
// does not take (answers to its own requests, say, which it may send as
// fast as msgRate lets it).
func (c *client) send(m proto.Msg) {
	n := size(m)
	if c.queued.Add(n) > maxQueued {
		c.queued.Add(-n)
		c.close()
		return
	}
	select {
	case c.out <- m:
	case <-c.done:
		c.queued.Add(-n)
	default:
		c.queued.Add(-n)
		c.close()
	}
}

// pass hands c a message from another client. A PC whose queue is half full,
// by messages or by bytes, drops it instead of being dropped as a slow
// consumer: a flood from one phone must not cut the PC off, and with it
// every session it has. False when the message was dropped.
func (c *client) pass(m proto.Msg) bool {
	if c.role != proto.RoleHost {
		c.send(m)
		return true
	}
	if len(c.out) >= cap(c.out)/2 {
		return false
	}
	n := size(m)
	if c.queued.Add(n) > maxQueued/2 {
		c.queued.Add(-n)
		return false
	}
	select {
	case c.out <- m:
		return true
	default:
		c.queued.Add(-n)
		return false
	}
}

// sent notes that m, taken from c.out, has been written, or given up on.
func (c *client) sent(m proto.Msg) { c.queued.Add(-size(m)) }

func (c *client) close() { c.closeOnce.Do(func() { close(c.done) }) }

// closed says whether c is on its way out: closed, maybe not unregistered yet.
func (c *client) closed() bool {
	select {
	case <-c.done:
		return true
	default:
		return false
	}
}

// bucket is a token bucket: it holds up to burst tokens and gains rate of
// them a second.
type bucket struct {
	tokens float64
	at     time.Time
}

func (b *bucket) take(now time.Time, rate, burst float64) bool {
	switch {
	case b.at.IsZero():
		b.tokens, b.at = burst, now
	case now.After(b.at): // (connections that share a bucket may come with their times out of order)
		b.tokens = math.Min(burst, b.tokens+now.Sub(b.at).Seconds()*rate)
		b.at = now
	}
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

// full says whether b, last taken from at its at, holds its whole burst
// again by now: as good as a new one.
func (b *bucket) full(now time.Time, rate, burst float64) bool {
	return now.Sub(b.at).Seconds()*rate >= burst
}

type pairCode struct {
	hostID  string
	expires time.Time
}

// session is what the server knows of a session whose connect it passed on.
// It belongs to the phone and the PC by their IDs, not to their connections:
// since protocol 7 a session outlives its signaling connections, and its
// messages and the phone's TURN credentials (see turnAuth) must keep working
// while either side reconnects.
type session struct {
	phoneID, hostID     string
	addr                string    // where the phone's connect came from (client.addr; see room)
	phone, host         *client   // where its messages go; nil while that side is away
	phoneAway, hostAway time.Time // since when that side has been away; zero while it is here
	accepted            bool      // the PC accepted it: the phone has TURN credentials for it
	created             time.Time
}

// attach makes c its side's connection of s, when c is one of the two sides;
// false when it is neither. A connection on its way out is not taken (what
// it still sends is passed on): unregister hands its sessions on.
func (s *session) attach(c *client) bool {
	switch {
	case c.role == proto.RolePhone && c.id == s.phoneID:
		if !c.closed() {
			s.phone, s.phoneAway = c, time.Time{}
		}
	case c.role == proto.RoleHost && c.id == s.hostID:
		if !c.closed() {
			s.host, s.hostAway = c, time.Time{}
		}
	default:
		return false
	}
	return true
}

// pairing is a pairing in progress between a PC and a phone, kept by their
// IDs: the phone's connection may change in the middle of it.
type pairing struct {
	until     time.Time
	confirmed bool       // the phone's confirmation went to the PC: what the PC says next is its last word
	last      *proto.Msg // that last word, given again to each new connection of the phone until `until`
}

// yes says whether the PC's last word on w was that it keeps the phone.
func (w *pairing) yes() bool { return w.last != nil && w.last.T == proto.TPaired }

func pairKey(hostID, phoneID string) string { return hostID + "/" + phoneID }

func pairPhone(key string) string { return key[strings.IndexByte(key, '/')+1:] }

type hub struct {
	mu       sync.Mutex
	hosts    map[string]*client
	phones   map[string]map[*client]bool
	seq      uint64
	codes    map[string]*pairCode
	pending  map[string]*pairing    // by pairKey
	sessions map[string]*session    // by sid
	claims   map[string][]time.Time // per address (client.addr), for rate limiting pair claims
	asks     map[string]*bucket     // per address, for rate limiting connects and unpairs (see handle)

	secret     []byte
	publicIP   string
	port       string
	stun       []string
	udpPublic  bool            // whether the provider lets UDP reach this server
	allowHosts map[string]bool // host IDs allowed to register; empty allows any
	open       bool            // TURN credentials even without an allow list (-open)

	after func(time.Duration, func()) // time.AfterFunc (tests run what is due themselves)
}

func newHub(secret []byte, publicIP, port string, stun []string, udpPublic bool, allowHosts map[string]bool, open bool) *hub {
	h := &hub{
		hosts:      map[string]*client{},
		phones:     map[string]map[*client]bool{},
		codes:      map[string]*pairCode{},
		pending:    map[string]*pairing{},
		sessions:   map[string]*session{},
		claims:     map[string][]time.Time{},
		asks:       map[string]*bucket{},
		secret:     secret,
		publicIP:   publicIP,
		port:       port,
		stun:       stun,
		udpPublic:  udpPublic,
		allowHosts: allowHosts,
		open:       open,
		after:      func(d time.Duration, f func()) { time.AfterFunc(d, f) },
	}
	go h.janitor()
	return h
}

func (h *hub) janitor() {
	for range time.Tick(time.Minute) {
		h.sweep(time.Now())
	}
}

// sweep forgets what has run out: pairing codes, claim records, the buckets
// of addresses that have not asked for a while, pairings, and sessions that
// one side's connection left long ago, that the PC never accepted, or that
// are a day old.
func (h *hub) sweep(now time.Time) {
	away := func(since time.Time) bool { return !since.IsZero() && now.Sub(since) > sessionAwayFor }
	h.mu.Lock()
	defer h.mu.Unlock()
	for code, pc := range h.codes {
		if now.After(pc.expires) {
			delete(h.codes, code)
		}
	}
	for addr, ts := range h.claims {
		if len(ts) == 0 || now.Sub(ts[len(ts)-1]) > 10*time.Minute {
			delete(h.claims, addr)
		}
	}
	for addr, b := range h.asks {
		if b.full(now, addrAskRate, addrAskBurst) {
			delete(h.asks, addr)
		}
	}
	for k, w := range h.pending {
		if !now.Before(w.until) {
			delete(h.pending, k)
		}
	}
	for sid, s := range h.sessions {
		if now.Sub(s.created) > sessionMaxAge || away(s.phoneAway) || away(s.hostAway) ||
			(!s.accepted && now.Sub(s.created) > connectWaitFor) {
			delete(h.sessions, sid)
		}
	}
}

// --- TURN credentials (time-limited, HMAC of the username) ---
//
// Only hosts on the allow list get credentials, named "expiry:hostID".
// Phones only get them for a session such a host accepted, named
// "expiry:phoneID:sid"; they work while the server keeps that session: until
// it ends (bye, reject, unpair), until a side's connection has been gone for
// sessionAwayFor, a day at most. Without an allow list nobody gets any
// (unless the server runs with -open): anyone may register a key as a host,
// and the relay would be open to strangers.

func (h *hub) turnPassword(username string) string {
	m := hmac.New(sha1.New, h.secret)
	m.Write([]byte(username))
	return base64.StdEncoding.EncodeToString(m.Sum(nil))
}

// relayOpen says whether the server hands out TURN credentials at all.
func (h *hub) relayOpen() bool { return len(h.allowHosts) > 0 || h.open }

func (h *hub) stunOnly() []proto.ICEServer {
	var servers []proto.ICEServer
	if h.udpPublic {
		servers = append(servers, proto.ICEServer{URLs: []string{"stun:" + net.JoinHostPort(h.publicIP, h.port)}})
	}
	if len(h.stun) > 0 {
		servers = append(servers, proto.ICEServer{URLs: h.stun})
	}
	return servers
}

// iceFor returns ICE servers with TURN credentials for a host (sid == "")
// or for a phone inside session sid.
func (h *hub) iceFor(id, sid string) []proto.ICEServer {
	if !h.relayOpen() {
		return h.stunOnly()
	}
	user := fmt.Sprintf("%d:%s", time.Now().Add(24*time.Hour).Unix(), id)
	if sid != "" {
		user = fmt.Sprintf("%d:%s:%s", time.Now().Add(12*time.Hour).Unix(), id, sid)
	}
	addr := net.JoinHostPort(h.publicIP, h.port)
	turnURLs := []string{"turn:" + addr + "?transport=tcp"}
	if h.udpPublic {
		turnURLs = append([]string{"turn:" + addr + "?transport=udp"}, turnURLs...)
	}
	return append([]proto.ICEServer{{URLs: turnURLs, Username: user, Credential: h.turnPassword(user)}}, h.stunOnly()...)
}

func (h *hub) turnAuth(ra *turn.RequestAttributes) (string, []byte, bool) {
	if !h.relayOpen() {
		return "", nil, false
	}
	parts := strings.SplitN(ra.Username, ":", 3)
	if len(parts) < 2 {
		return "", nil, false
	}
	ts, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || time.Now().Unix() > ts {
		return "", nil, false
	}
	if len(parts) == 2 {
		// A host's: it must still be on the list.
		if len(h.allowHosts) > 0 && !h.allowHosts[parts[1]] {
			return "", nil, false
		}
	} else {
		// A phone's: its session must still be known, by the phone's ID
		// (its connection may have changed meanwhile).
		h.mu.Lock()
		s := h.sessions[parts[2]]
		ok := s != nil && s.accepted && s.phoneID == parts[1]
		h.mu.Unlock()
		if !ok {
			return "", nil, false
		}
	}
	return ra.Username, turn.GenerateAuthKey(ra.Username, ra.Realm, h.turnPassword(ra.Username)), true
}

// --- WebSocket handling ---

// What a PC opens for pairing: since 2026-12-06 only the three digits of its
// code that find it (see proto.PairOpen), before that the whole code.
var codeRe = regexp.MustCompile(`^[0-9]{3,8}$`)

// A device's ID, as proto.IDOf makes it.
var idRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// How long a session's id may be.
const minSid, maxSid = 8, 64

// validSid reports whether s will do as a session's id: minSid to maxSid
// letters, digits, '-' and '_' (a phone takes "p" and 24 hex digits). It
// is what the PC takes (internal/host's validSid, the same rule): the id
// goes into its log, and begins each of the session's lines there.
func validSid(s string) bool {
	if len(s) < minSid || len(s) > maxSid {
		return false
	}
	for _, c := range []byte(s) {
		if (c < '0' || c > '9') && (c < 'a' || c > 'z') && (c < 'A' || c > 'Z') && c != '-' && c != '_' {
			return false
		}
	}
	return true
}

func (h *hub) serveWS(w http.ResponseWriter, r *http.Request) {
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	conn.SetReadLimit(readLimit)
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()

	ip, _, _ := net.SplitHostPort(r.RemoteAddr)
	cl, err := h.handshake(ctx, conn, ip)
	if err != nil {
		_ = wsjson.Write(ctx, conn, proto.Msg{T: proto.TError, Err: err.Error()})
		return
	}
	h.join(cl)
	defer h.unregister(cl)
	if cl.role == proto.RoleHost && !h.relayOpen() {
		log.Printf("host %s (%q) connected from %s, without TURN relay: put its ID into the server's hosts file to give it one", cl.id, cl.name, ip)
	} else {
		log.Printf("%s %s (%q) connected from %s", cl.role, cl.id, cl.name, ip)
	}

	// Writer.
	go func() {
		defer cancel()
		ping := time.NewTicker(25 * time.Second)
		defer ping.Stop()
		for {
			select {
			case m := <-cl.out:
				wctx, wcancel := context.WithTimeout(ctx, 10*time.Second)
				err := wsjson.Write(wctx, conn, m)
				wcancel()
				cl.sent(m)
				if err != nil {
					return
				}
			case <-ping.C:
				pctx, pcancel := context.WithTimeout(ctx, 15*time.Second)
				err := conn.Ping(pctx)
				pcancel()
				if err != nil {
					return
				}
			case <-cl.done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()

	for {
		var m proto.Msg
		if err := wsjson.Read(ctx, conn, &m); err != nil {
			log.Printf("%s %s disconnected", cl.role, cl.id)
			return
		}
		h.handle(cl, m, time.Now())
	}
}

func (h *hub) handshake(ctx context.Context, conn *websocket.Conn, ip string) (*client, error) {
	hctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	nb := make([]byte, 24)
	_, _ = rand.Read(nb)
	nonce := base64.StdEncoding.EncodeToString(nb)
	if err := wsjson.Write(hctx, conn, proto.New(proto.TChallenge, proto.Challenge{Nonce: nonce})); err != nil {
		return nil, err
	}
	var m proto.Msg
	if err := wsjson.Read(hctx, conn, &m); err != nil || m.T != proto.THello {
		return nil, fmt.Errorf("expected hello")
	}
	var hello proto.Hello
	if err := m.Decode(&hello); err != nil {
		return nil, fmt.Errorf("bad hello")
	}
	if hello.Role != proto.RoleHost && hello.Role != proto.RolePhone {
		return nil, fmt.Errorf("bad role")
	}
	if hello.Ver != proto.Version {
		return nil, fmt.Errorf("unsupported version %d", hello.Ver)
	}
	pub, err := proto.ParsePub(hello.Pub)
	if err != nil {
		return nil, fmt.Errorf("bad key")
	}
	if err := wsjson.Read(hctx, conn, &m); err != nil || m.T != proto.TAuth {
		return nil, fmt.Errorf("expected auth")
	}
	var auth proto.Auth
	if err := m.Decode(&auth); err != nil || !proto.Verify(pub, proto.AuthPayload(hello.Role, nonce), auth.Sig) {
		return nil, fmt.Errorf("auth failed")
	}
	id := proto.IDOf(hello.Pub)
	if hello.Role == proto.RoleHost && len(h.allowHosts) > 0 && !h.allowHosts[id] {
		log.Printf("refused unknown host %s from %s", id, ip)
		return nil, fmt.Errorf("host-not-allowed")
	}
	addr := ip
	if a := net.ParseIP(ip); a != nil {
		addr = ipKey(a)
	}
	return newClient(id, hello.Role, cleanName(hello.Name), hello.Pub, addr), nil
}

// cleanName makes a device's name safe to log and to pass on: no control
// characters (a newline would start a log line of the sender's making), and
// at most maxName characters, cut between characters rather than inside one.
func cleanName(s string) string {
	s = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) || r == '\u2028' || r == '\u2029' {
			return ' '
		}
		return r
	}, s)
	if r := []rune(s); len(r) > maxName {
		s = string(r[:maxName])
	}
	return s
}

// join takes in a client that has proved its key. Its welcome is queued
// before it is registered, that is before anything another client does can
// be sent to it: a PC takes any other first message for a failed sign-in,
// and an app an error before its welcome.
func (h *hub) join(c *client) {
	ice := h.stunOnly()
	if c.role == proto.RoleHost {
		ice = h.iceFor(c.id, "")
	}
	c.send(proto.New(proto.TWelcome, proto.Welcome{ID: c.id, ICE: ice}))
	h.register(c)
}

func (h *hub) register(c *client) {
	h.mu.Lock()
	h.seq++
	c.seq = h.seq
	if c.role == proto.RoleHost {
		if old := h.hosts[c.id]; old != nil {
			old.close()
		}
		h.hosts[c.id] = c
	} else {
		if h.phones[c.id] == nil {
			h.phones[c.id] = map[*client]bool{}
		}
		h.phones[c.id][c] = true
	}
	// The device's sessions are its again: those that went on while it was
	// away, and those that still point at a connection it has left behind
	// (one the server has not yet found dead).
	for _, s := range h.sessions {
		s.attach(c)
	}
	// And, in a moment, a pairing's last word that may not have reached it.
	later := c.role == proto.RolePhone && len(h.lastWords(c.id, time.Now())) > 0
	h.mu.Unlock()
	if later {
		h.after(pairWordAfter, func() { h.resendWords(c) })
	}
}

// lastWords lists the PC's last words on pairings that are kept for phone
// id (h.mu held).
func (h *hub) lastWords(id string, now time.Time) []proto.Msg {
	var words []proto.Msg
	for k, w := range h.pending {
		if w.last != nil && now.Before(w.until) && pairPhone(k) == id {
			words = append(words, *w.last)
		}
	}
	return words
}

// resendWords gives phone connection c the last words still kept for its
// phone, pairWordAfter after it registered: an app that is beginning a
// pairing sends its claim along with its sign-in, and the claim drops what
// is kept of the pairings before, whose last word that app would take for
// the answer to its new claim.
func (h *hub) resendWords(c *client) {
	if c.closed() {
		return
	}
	h.mu.Lock()
	words := h.lastWords(c.id, time.Now())
	h.mu.Unlock()
	for _, m := range words {
		c.send(m)
	}
}

func (h *hub) unregister(c *client) {
	c.close()
	now := time.Now()
	h.mu.Lock()
	// Another connection of the same device, the newest, takes over its
	// sessions (a PC that reconnected has already taken them).
	var heir *client
	if c.role == proto.RoleHost {
		if h.hosts[c.id] == c {
			delete(h.hosts, c.id)
		} else if o := h.hosts[c.id]; o != nil && !o.closed() {
			heir = o
		}
	} else if set := h.phones[c.id]; set != nil {
		delete(set, c)
		for o := range set {
			if !o.closed() && (heir == nil || o.seq > heir.seq) {
				heir = o
			}
		}
		if len(set) == 0 {
			delete(h.phones, c.id)
		}
	}
	type note struct {
		to  *client
		sid string
	}
	var notify []note
	for sid, s := range h.sessions {
		var other *client
		switch {
		case s.phone == c && heir != nil:
			s.phone = heir
			continue
		case s.host == c && heir != nil:
			s.host = heir
			continue
		case s.phone == c:
			s.phone, s.phoneAway, other = nil, now, s.host
		case s.host == c:
			s.host, s.hostAway, other = nil, now, s.phone
		default:
			continue
		}
		// An accepted session stays (see session) until it ends or this
		// side has been away too long; the other side is told all the
		// same, as it always was. One the PC has not accepted is not worth
		// keeping.
		if !s.accepted {
			delete(h.sessions, sid)
		}
		if other != nil {
			notify = append(notify, note{other, sid})
		}
	}
	h.mu.Unlock()
	for _, n := range notify {
		n.to.pass(proto.Msg{T: proto.TBye, Sid: n.sid, Err: "peer-gone"})
	}
}

// fail sends c an error about session sid, or about none (sid ""). The
// server's errors, by err:
//
// To a PC, about no session:
//   - bad-code: what its pair-open asks for is not a code (see codeRe).
//   - code-taken: another PC has that code open.
//
// To a phone, about no session:
//   - bad-message: a pairing claim too large (see maxToken).
//   - too-many-attempts: too many claims from its address (see TPairClaim).
//   - invalid-code: no PC that is here has that code open.
//   - host-offline: an unpair for a PC that is not here.
//   - host-busy: a pairing claim or confirmation, or an unpair, that the
//     PC's queue was too full to take (see client.pass): it did not go on
//     to the PC. An unpair that did is answered with an unpair. An app
//     that does not know host-busy in answer to its unpair takes no notice
//     of it: to that app it is as if no answer came.
//   - and a PC's refusal of a pairing, passed on as pair-rejected,
//     invalid-code or too-many-attempts (see TPairResult).
//
// To a phone, about the session of its connect:
//   - bad-message: the sid is not one (see validSid); one too long is not
//     sent back.
//   - too-large: options of more than maxOpts.
//   - host-offline: the PC is not here, or the sid is a session's already,
//     whoever's (see TConnect).
//   - server-busy, too-many-connects, too-many-sessions: see room.
//   - host-busy: the PC's queue was too full to take the connect.
//
// The app puts these in words in SessionConnect.kt (a connect's) and
// MainScreen.kt (pairing, unpairing): one added here shows there as its
// code (an unpair's, as no answer) until it has words of its own.
//
// Before its welcome, a client is sent an error that ends its sign-in
// (host-not-allowed, auth failed, unsupported version N and the like: see
// handshake), and its connection with it.
func (h *hub) fail(c *client, sid, err string) {
	c.send(proto.Msg{T: proto.TError, Sid: sid, Err: err})
}

// handle passes a message of c on to dispatch, unless c sends faster than
// any app or PC does: then it is dropped. Connects and unpairs, which make
// the PC work and log and need no more than a key anyone can make, are
// limited per connection and per address as well: one address may open
// many connections.
//
// A PC's rejects are not counted. Each answers a connect that was counted
// as its phone sent it, and a crowd of addresses, each within its limits,
// can send a PC more connects than it may send messages: its answers would
// use up its limit, and what it says to its own phone (an accept, an answer,
// candidates) be dropped, while the strangers' sessions it could not end
// stayed. dispatch passes on a reject for a session of the PC's own alone,
// which the reject ends: one for each connect at most.
func (h *hub) handle(c *client, m proto.Msg, now time.Time) {
	if c.role == proto.RoleHost && m.T == proto.TReject {
		if validSid(m.Sid) { // (the only sids sessions have)
			h.dispatch(c, m)
		}
		return
	}
	ok := c.msgs.take(now, msgRate, msgBurst)
	if ok && (m.T == proto.TConnect || m.T == proto.TUnpair) {
		ok = c.asks.take(now, askRate, askBurst) && h.askFrom(c.addr, now)
	}
	if !ok {
		if !c.noisy {
			c.noisy = true
			log.Printf("%s %s sends too fast: dropping messages (the first a %q)", c.role, c.id, m.T)
		}
		return
	}
	h.dispatch(c, m)
}

// askFrom takes a token from the bucket of connects and unpairs of address
// addr, when there is one.
func (h *hub) askFrom(addr string, now time.Time) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	b := h.asks[addr]
	if b == nil {
		b = new(bucket)
		h.asks[addr] = b
	}
	return b.take(now, addrAskRate, addrAskBurst)
}

// room says why the server takes no more sessions of phone connection c's,
// or "" when it does (h.mu held). Besides the server's own limit: no more
// than maxOpenConnects that their PCs have not accepted yet on one
// connection, and no more than maxAddrSessions in all from one address. A
// session the PC accepted is kept while both sides stay, a day at most, and
// where anyone may register a PC (no allow list) anyone's PC may accept
// whatever its own phones ask: at a session a second, one address alone
// would have the server's room for sessions in an hour, and every other
// phone told the server is busy.
func (h *hub) room(c *client) string {
	if len(h.sessions) >= maxSessions {
		return "server-busy"
	}
	open, fromAddr := 0, 0
	for _, s := range h.sessions {
		if s.phone == c && !s.accepted {
			open++
		}
		if s.addr == c.addr {
			fromAddr++
		}
	}
	switch {
	case open >= maxOpenConnects:
		return "too-many-connects"
	case fromAddr >= maxAddrSessions:
		return "too-many-sessions"
	}
	return ""
}

// trimAccepted has PC hostID, which has just accepted session sid, keep
// maxHostSessions accepted sessions at most, by forgetting the oldest of
// the others (h.mu held). A PC runs one session at a time and ends the one
// before with a bye: of so many, the oldest is long over, its bye lost on
// the way. And a PC that keeps all it accepts (where anyone may register
// one, and its phones come from many addresses) holds no more of the
// server's room than that.
func (h *hub) trimAccepted(hostID, sid string) {
	n, oldest := 0, ""
	for id, s := range h.sessions {
		if s.hostID != hostID || !s.accepted {
			continue
		}
		n++
		if id != sid && (oldest == "" || s.created.Before(h.sessions[oldest].created)) {
			oldest = id
		}
	}
	if n > maxHostSessions && oldest != "" {
		delete(h.sessions, oldest)
	}
}

// phoneConns lists the connections of a phone (h.mu held).
func (h *hub) phoneConns(id string) []*client {
	var cs []*client
	for c := range h.phones[id] {
		cs = append(cs, c)
	}
	return cs
}

func (h *hub) dispatch(c *client, m proto.Msg) {
	switch m.T {
	case proto.TPairOpen:
		if c.role != proto.RoleHost {
			return
		}
		var p proto.PairOpen
		if m.Decode(&p) != nil || !codeRe.MatchString(p.Code) {
			h.fail(c, "", "bad-code")
			return
		}
		ttl := time.Duration(p.TTL) * time.Second
		if ttl <= 0 || ttl > 10*time.Minute {
			ttl = 10 * time.Minute
		}
		h.mu.Lock()
		for code, pc := range h.codes {
			if pc.hostID == c.id {
				delete(h.codes, code)
			}
		}
		if _, taken := h.codes[p.Code]; taken {
			h.mu.Unlock()
			h.fail(c, "", "code-taken")
			return
		}
		h.codes[p.Code] = &pairCode{hostID: c.id, expires: time.Now().Add(ttl)}
		h.mu.Unlock()
		c.send(proto.Msg{T: proto.TPairOpen})

	case proto.TPairClaim:
		if c.role != proto.RolePhone {
			return
		}
		var p proto.PairClaim
		if m.Decode(&p) != nil {
			return
		}
		if len(p.X) > maxToken {
			h.fail(c, "", "bad-message")
			return
		}
		h.mu.Lock()
		now := time.Now()
		// The phone begins a pairing (whatever comes of this claim): the
		// last word on an earlier one must not reach it any more.
		for k, o := range h.pending {
			if o.last != nil && pairPhone(k) == c.id {
				delete(h.pending, k)
			}
		}
		recent := h.claims[c.addr][:0]
		for _, t := range h.claims[c.addr] {
			if now.Sub(t) < 10*time.Minute {
				recent = append(recent, t)
			}
		}
		if len(recent) >= 10 {
			h.claims[c.addr] = recent
			h.mu.Unlock()
			h.fail(c, "", "too-many-attempts")
			return
		}
		h.claims[c.addr] = append(recent, now)
		pc := h.codes[p.Code]
		var host *client
		if pc != nil && now.Before(pc.expires) {
			host = h.hosts[pc.hostID]
		}
		var w *pairing
		if host != nil {
			w = &pairing{until: now.Add(pairWaitFor)}
			h.pending[pairKey(host.id, c.id)] = w
		}
		h.mu.Unlock()
		if host == nil {
			h.fail(c, "", "invalid-code")
			return
		}
		if !host.pass(proto.New(proto.TPairRequest, proto.PairRequest{PhoneID: c.id, PhonePub: c.pub, PhoneName: c.name, Code: p.Code, X: p.X})) {
			h.mu.Lock()
			if key := pairKey(host.id, c.id); h.pending[key] == w {
				delete(h.pending, key)
			}
			h.mu.Unlock()
			h.fail(c, "", "host-busy")
		}

	case proto.TPairConfirm:
		// The phone's confirmation of a pairing, passed on to the PC as it
		// is, for a pairing the PC is in the middle of.
		if c.role != proto.RolePhone {
			return
		}
		var p proto.PairConfirm
		if m.Decode(&p) != nil || len(p.Mac) > maxToken {
			return
		}
		now := time.Now()
		h.mu.Lock()
		w := h.pending[pairKey(p.HostID, c.id)]
		host := h.hosts[p.HostID]
		var again *proto.Msg
		switch {
		case w == nil || !now.Before(w.until):
			host = nil
		case w.yes():
			// The PC has kept the phone already, and the phone confirms
			// again (on a new connection, not knowing): the PC, asked
			// again, would refuse, as its exchange is over.
			again, host = w.last, nil
		case host != nil:
			w.confirmed = true
			if t := now.Add(pairWaitFor); t.After(w.until) {
				w.until = t
			}
		}
		h.mu.Unlock()
		switch {
		case again != nil:
			c.send(*again)
		case host != nil:
			if !host.pass(proto.New(proto.TPairConfirm, proto.PairConfirmReq{PhoneID: c.id, Mac: p.Mac})) {
				h.fail(c, "", "host-busy")
			}
		}

	case proto.TPairResult:
		if c.role != proto.RoleHost {
			return
		}
		var p proto.PairResult
		if m.Decode(&p) != nil || len(p.Y) > maxToken || len(p.Mac) > maxToken {
			return
		}
		word := proto.New(proto.TPaired, proto.Paired{HostID: c.id, HostPub: c.pub, HostName: p.HostName, Y: p.Y, Mac: p.Mac})
		if !p.OK {
			reason := "pair-rejected"
			if p.Reason == "invalid-code" || p.Reason == "too-many-attempts" {
				reason = p.Reason
			}
			word = proto.Msg{T: proto.TError, Err: reason}
		}
		now := time.Now()
		key := pairKey(c.id, p.PhoneID)
		h.mu.Lock()
		if p.OK && p.Y == "" {
			// The PC keeps the phone: its code is used up.
			for code, pc := range h.codes {
				if pc.hostID == c.id {
					delete(h.codes, code)
				}
			}
		}
		w := h.pending[key]
		if w == nil || !now.Before(w.until) {
			h.mu.Unlock()
			return
		}
		switch {
		case p.OK && p.Y != "" && w.confirmed:
			// An answer to a claim sent again before the phone had the
			// first answer: it has confirmed that one already, and an app
			// from before 2026-12-07 would take this for the last word.
			h.mu.Unlock()
			return
		case p.OK && p.Y != "":
			// The PC's part of the exchange (see proto.PairOpen): the phone
			// checks it and confirms, and the PC answers once more. Its code
			// stays open meanwhile: a phone that typed it wrong tries again,
			// and the PC counts the attempts.
			w.until = now.Add(pairWaitFor)
		case w.confirmed:
			// The PC's last word: it has saved the phone, or not. The
			// connection that sent the confirmation may be gone by now (a
			// phone changing networks), so the word is kept a while for the
			// phone's next connection. Once the PC said yes, its answer to a
			// confirmation sent again changes nothing.
			if !w.yes() {
				w.last = &word
			}
			word = *w.last
			w.until = now.Add(pairKeepFor)
		default:
			delete(h.pending, key)
		}
		phones := h.phoneConns(p.PhoneID)
		h.mu.Unlock()
		for _, ph := range phones {
			ph.send(word)
		}

	case proto.TConnect:
		if c.role != proto.RolePhone {
			return
		}
		if !validSid(m.Sid) {
			// The PC would drop it unseen (it takes no other), and the phone
			// never hear. One too long is not sent back.
			sid := m.Sid
			if len(sid) > maxSid {
				sid = ""
			}
			h.fail(c, sid, "bad-message")
			return
		}
		var p proto.Connect
		if m.Decode(&p) != nil {
			return
		}
		if len(p.Opts) > maxOpts {
			h.fail(c, m.Sid, "too-large")
			return
		}
		h.mu.Lock()
		host := h.hosts[p.HostID]
		// A sid that is a session's already, whoever's, is refused as if the
		// PC were not here, and that session left as it is. (The app makes a
		// new sid for each connect.)
		reason := "host-offline"
		if host != nil && h.sessions[m.Sid] == nil {
			reason = h.room(c)
		}
		if reason == "" {
			h.sessions[m.Sid] = &session{phoneID: c.id, hostID: host.id, addr: c.addr, phone: c, host: host, created: time.Now()}
		}
		h.mu.Unlock()
		if reason != "" {
			h.fail(c, m.Sid, reason)
			return
		}
		req, _ := json.Marshal(proto.ConnectReq{PhoneID: c.id, PhonePub: c.pub, PhoneName: c.name, Opts: p.Opts, ICE: h.iceFor(host.id, "")})
		if !host.pass(proto.Msg{T: proto.TConnect, Sid: m.Sid, From: c.id, D: req}) {
			h.mu.Lock()
			if s := h.sessions[m.Sid]; s != nil && !s.accepted {
				delete(h.sessions, m.Sid)
			}
			h.mu.Unlock()
			h.fail(c, m.Sid, "host-busy")
		}

	case proto.TAccept, proto.TReject, proto.TSignal, proto.TBye:
		fromHost := c.role == proto.RoleHost
		if !fromHost && (m.T == proto.TAccept || m.T == proto.TReject) {
			return // the PC's to say
		}
		h.mu.Lock()
		s := h.sessions[m.Sid]
		if s == nil || !s.attach(c) {
			h.mu.Unlock()
			return
		}
		to, phoneID := s.host, s.phoneID
		if fromHost {
			to = s.phone
		}
		switch m.T {
		case proto.TBye, proto.TReject:
			delete(h.sessions, m.Sid)
		case proto.TAccept:
			if !s.accepted {
				s.accepted = true
				h.trimAccepted(s.hostID, m.Sid)
			}
		}
		h.mu.Unlock()
		if to == nil {
			return // that side is away
		}
		d := m.D
		if m.T == proto.TAccept {
			d, _ = json.Marshal(proto.Accept{ICE: h.iceFor(phoneID, m.Sid)})
		}
		to.pass(proto.Msg{T: m.T, Sid: m.Sid, From: c.id, D: d, Err: m.Err})

	case proto.TUnpair:
		if c.role != proto.RolePhone {
			return
		}
		var p proto.Unpair
		if m.Decode(&p) != nil || len(p.Sig) > maxToken {
			return
		}
		h.mu.Lock()
		host := h.hosts[p.HostID]
		// The phone's sessions with that PC end here, and their TURN
		// credentials with them, whether the request reaches the PC or not.
		for sid, s := range h.sessions {
			if s.phoneID == c.id && s.hostID == p.HostID {
				delete(h.sessions, sid)
			}
		}
		h.mu.Unlock()
		if host == nil {
			h.fail(c, "", "host-offline")
			return
		}
		// The phone is told whether the request went on: an unpair says it
		// is queued for the PC's connection (all the server can know of it),
		// host-busy that the PC's queue was too full to take it (see fail).
		d, _ := json.Marshal(proto.UnpairReq{PhoneID: c.id, PhonePub: c.pub, Sig: p.Sig})
		if !host.pass(proto.Msg{T: proto.TUnpair, From: c.id, D: d}) {
			h.fail(c, "", "host-busy")
			return
		}
		c.send(proto.Msg{T: proto.TUnpair})

	case proto.TStatus:
		var p proto.Status
		if m.Decode(&p) != nil {
			return
		}
		// Only what may be a PC's ID is answered: the answer carries the
		// IDs back, and anything else could come back six times as large
		// (json.Marshal escapes a "<" in six bytes), a request of 64 KB an
		// answer of nearly 400 KB queued for the asker (see client.send).
		// One left out reads as offline, as it is.
		online := map[string]bool{}
		h.mu.Lock()
		for i, id := range p.HostIDs {
			if i >= maxStatusIDs {
				break
			}
			if idRe.MatchString(id) {
				online[id] = h.hosts[id] != nil
			}
		}
		h.mu.Unlock()
		c.send(proto.New(proto.TStatus, proto.Status{Online: online}))
	}
}
