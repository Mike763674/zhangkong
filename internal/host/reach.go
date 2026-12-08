//go:build windows

package host

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode"

	"palmdesk/internal/win"
)

// Can this PC be reached from outside?
//
// The PC has addresses of its own on the internet (IPv6). Whether a stranger
// can open a connection to them is the router's decision, and on a PC whose
// own firewall is off the router is all that stands between the internet
// and what the PC listens on (file sharing and the like). The host cannot
// see that from inside. A phone out on the mobile network can: it stands
// where a stranger stands. So now and then (reachEvery), when such a phone
// is connected, the host opens two ports on its own address for a few
// seconds, tells the phone through the session where they are and a word to
// say there, and sees whether the word arrives.
//
// The two ports answer one thing only, that word (16 random bytes the phone
// was given a moment before through the encrypted session), with "ok"; they
// take a handful of connections and are closed after reachWait whatever
// happens. There is nothing behind them to get into. What came of it goes
// into the log, reach.json and the status.
const (
	reachEvery = 7 * 24 * time.Hour
	reachRetry = time.Hour       // after a try that could not tell
	reachAfter = 6 * time.Second // into a session: the picture comes first
	reachWait  = 9 * time.Second
)

// ReachResult is what the last try found.
type ReachResult struct {
	At time.Time `json:"at"`
	// Verdict: "open" (a connection from outside got through), "closed"
	// (none did) or "unknown" (the try could not tell).
	Verdict  string `json:"verdict"`
	TCP      string `json:"tcp"` // what the phone saw
	UDP      string `json:"udp"`
	Net      string `json:"net"`      // the phone's network: "cellular" or "other"
	Firewall string `json:"firewall"` // this PC's own firewall
	Note     string `json:"note,omitempty"`
}

func reachFile() string { return filepath.Join(DataDir, "reach.json") }

// LastReach is the last result, if there is one.
func LastReach() (ReachResult, bool) {
	var r ReachResult
	b, err := os.ReadFile(reachFile())
	if err != nil || json.Unmarshal(b, &r) != nil || r.Verdict == "" {
		return r, false
	}
	return r, true
}

// Summary is the result in a line.
func (r ReachResult) Summary() string {
	what := map[string]string{
		"open":   "connections from outside reach this PC's IPv6 address",
		"closed": "connections from outside do not reach this PC's IPv6 address",
	}[r.Verdict]
	if what == "" {
		what = "could not tell (" + r.Note + ")"
	}
	return fmt.Sprintf("%s; this PC's firewall: %s; checked %s", what, r.Firewall, r.At.Format("2006-01-02 15:04"))
}

func reachDue(now time.Time) bool {
	r, ok := LastReach()
	if !ok {
		return true
	}
	if r.Verdict == "unknown" {
		return now.Sub(r.At) > reachRetry
	}
	return now.Sub(r.At) > reachEvery
}

var reachBusy atomic.Bool

type reachReply struct{ tcp, udp, net string }

// globalV6 reports whether ip is an IPv6 address out on the internet.
func globalV6(ip net.IP) bool {
	return ip != nil && ip.To4() == nil && len(ip) == net.IPv6len && ip[0]&0xe0 == 0x20
}

// reachVerdict decides from what arrived at the two ports (from: the
// addresses the word came from) and what the phone reported.
func reachVerdict(local net.IP, from []net.IP, reply *reachReply) (verdict, note string) {
	outside, inside := 0, 0
	for _, ip := range from {
		if sameNetwork(local.String(), ip.String()) {
			inside++
		} else {
			outside++
		}
	}
	switch {
	case outside > 0:
		return "open", ""
	case inside > 0:
		return "unknown", "the phone was on this PC's own network"
	case reply == nil:
		return "unknown", "the phone did not report"
	}
	for _, s := range []string{reply.tcp, reply.udp} {
		l := strings.ToLower(s)
		if strings.Contains(l, "unreachable") || strings.Contains(l, "enetunreach") || strings.Contains(l, "no route") {
			return "unknown", "the phone has no IPv6 route: " + s
		}
	}
	return "closed", ""
}

// maybeReach runs the try for this session when one is due and the phone
// is the right one for it: connected straight over the internet, IPv6 on
// both ends, not on this PC's network.
func (s *Session) maybeReach() {
	if s.opts.V < 8 || !reachDue(time.Now()) {
		return
	}
	select {
	case <-time.After(reachAfter):
	case <-s.done:
		return
	}
	// Once more: the connection may have come up twice (ICE reconnects
	// within a session), and the try of the first time may be over by now.
	if !reachDue(time.Now()) {
		return
	}
	s.mu.Lock()
	path, watching := s.path, s.connected && !s.paused
	s.mu.Unlock()
	local, remote := s.pairAddrs()
	if !watching || path != pathInternet || !globalV6(local) || !globalV6(remote) || sameNetwork(local.String(), remote.String()) {
		return
	}
	s.runReach(local)
}

// pairAddrs is the two ends of the path the session's packets take.
func (s *Session) pairAddrs() (local, remote net.IP) {
	s.mu.Lock()
	pc := s.pc
	s.mu.Unlock()
	if pc == nil || pc.SCTP() == nil {
		return nil, nil
	}
	pair, err := pc.SCTP().Transport().ICETransport().GetSelectedCandidatePair()
	if err != nil || pair == nil {
		return nil, nil
	}
	return net.ParseIP(pair.Local.Address), net.ParseIP(pair.Remote.Address)
}

// Reach runs the try now, with the phone that is connected (for the
// command line: after the router's settings were changed, say). It takes
// up to reachWait.
func (a *Agent) Reach() (string, error) {
	a.mu.Lock()
	s := a.sess
	a.mu.Unlock()
	switch {
	case s == nil || !s.watching():
		return "", fmt.Errorf("no phone is connected with the app in front: connect one (on mobile data, not on this network) and try again")
	case s.opts.V < 8:
		return "", fmt.Errorf("the phone's app is too old for this (it takes core 13)")
	}
	local, _ := s.pairAddrs()
	if !globalV6(local) {
		local = nil
		addrs, _ := net.InterfaceAddrs()
		for _, ad := range addrs {
			if n, ok := ad.(*net.IPNet); ok && globalV6(n.IP) {
				local = n.IP
				break
			}
		}
	}
	if local == nil {
		return "", fmt.Errorf("this PC has no IPv6 address on the internet: nothing to reach")
	}
	res, ok := s.runReach(local)
	if !ok {
		return "", fmt.Errorf("the check did not run (another one is running, or the ports could not be opened)")
	}
	return fmt.Sprintf("%s (the phone, on its %s network, saw tcp: %s, udp: %s)", res.Summary(), res.Net, res.TCP, res.UDP), nil
}

// runReach is the try itself, on this PC's address local.
func (s *Session) runReach(local net.IP) (ReachResult, bool) {
	if !reachBusy.CompareAndSwap(false, true) {
		return ReachResult{}, false
	}
	defer reachBusy.Store(false)

	word := make([]byte, 16)
	if _, err := rand.Read(word); err != nil {
		return ReachResult{}, false
	}
	ln, err := net.ListenTCP("tcp6", &net.TCPAddr{IP: local})
	if err != nil {
		s.log.Printf("router check: %v", err)
		return ReachResult{}, false
	}
	defer ln.Close()
	pk, err := net.ListenUDP("udp6", &net.UDPAddr{IP: local})
	if err != nil {
		s.log.Printf("router check: %v", err)
		return ReachResult{}, false
	}
	defer pk.Close()
	deadline := time.Now().Add(reachWait)
	_ = ln.SetDeadline(deadline)
	_ = pk.SetDeadline(deadline)

	hits := make(chan net.IP, 32)
	hit := func(ip net.IP) {
		select {
		case hits <- ip:
		default:
		}
	}
	go func() {
		for i := 0; i < 4; i++ {
			c, err := ln.AcceptTCP()
			if err != nil {
				return
			}
			go func() {
				defer c.Close()
				_ = c.SetDeadline(time.Now().Add(3 * time.Second))
				buf := make([]byte, len(word))
				if _, err := io.ReadFull(c, buf); err != nil || subtle.ConstantTimeCompare(buf, word) != 1 {
					return
				}
				_, _ = c.Write([]byte("ok"))
				if a, ok := c.RemoteAddr().(*net.TCPAddr); ok {
					hit(a.IP)
				}
			}()
		}
	}()
	go func() {
		buf := make([]byte, 64)
		for i := 0; i < 16; i++ {
			n, from, err := pk.ReadFromUDP(buf)
			if err != nil {
				return
			}
			if n == len(word) && subtle.ConstantTimeCompare(buf[:n], word) == 1 {
				_, _ = pk.WriteToUDP([]byte("ok"), from)
				hit(from.IP)
			}
		}
	}()

	replies := make(chan reachReply, 1)
	s.mu.Lock()
	s.reachCh = replies
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.reachCh = nil
		s.mu.Unlock()
	}()
	s.sendCtrl(map[string]any{"t": "reach", "a": local.String(), "tcp": ln.Addr().(*net.TCPAddr).Port, "udp": pk.LocalAddr().(*net.UDPAddr).Port, "k": hex.EncodeToString(word)})

	var reply *reachReply
	var from []net.IP
	timeout := time.After(time.Until(deadline))
wait:
	for {
		select {
		case r := <-replies:
			reply = &r
			// The phone is done: what it sent has arrived by now, or will not.
			timeout = time.After(400 * time.Millisecond)
		case ip := <-hits:
			from = append(from, ip)
		case <-timeout:
			break wait
		case <-s.done:
			break wait
		}
	}
	res := ReachResult{At: time.Now(), Firewall: win.FirewallState()}
	res.Verdict, res.Note = reachVerdict(local, from, reply)
	if reply != nil {
		res.TCP, res.UDP, res.Net = logSafe(reply.tcp, 100), logSafe(reply.udp, 100), logSafe(reply.net, 20)
	}
	if b, err := json.MarshalIndent(res, "", "  "); err == nil {
		_ = writeFileWhole(reachFile(), b)
	}
	s.log.Printf("router check: %s (the phone, on its %s network, saw tcp: %s, udp: %s)", res.Summary(), res.Net, res.TCP, res.UDP)
	return res, true
}

// logSafe makes a string from outside fit for a log line: one line, no
// control characters (see oddRune), at most n characters.
func logSafe(s string, n int) string {
	r := []rune(s)
	if len(r) > n {
		r = r[:n]
	}
	for i, c := range r {
		if oddRune(c) {
			r[i] = ' '
		}
	}
	return string(r)
}

// oddRune reports whether c has no place in a line of the log or in a file
// name: a control character, one of Unicode's own line breaks (U+0085,
// U+2028, U+2029), or a mark that turns text around (an editor would show
// a line, or Explorer a name, other than the one written).
func oddRune(c rune) bool {
	return unicode.IsControl(c) || c == 0x2028 || c == 0x2029 || unicode.Is(unicode.Bidi_Control, c)
}
