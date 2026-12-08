//go:build windows

package host

import (
	"crypto/ecdsa"
	"encoding/json"
	"fmt"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/pion/webrtc/v4"

	"palmdesk/internal/proto"
)

// A connect that comes through the server names the phone that asks (its ID
// and key, which the server learns from every phone's hello: whoever runs
// the server knows them) and what it asks for. Until protocol 9 nothing in
// it was the phone's own: the server could ask for a session in a paired
// phone's name, which replaced the session in use (one on the local network
// too), set the virtual display to sizes of its choosing, and could do so
// every 45 seconds. It could not see the picture or work the PC: the
// answer and the candidates are signed by the phone, and DTLS is tied to
// them.
//
// From protocol 9 on a phone signs its connect (proto.ConnectAuth), and the
// PC checks here, before a session starts: that the signature is the
// phone's, made for this PC and this session id; that its time is within
// connectSkew of this PC's clock; and that the session id has not been taken
// before (a server can send a request again as often as it likes). Only the
// options signed count. A connect without a signature is still taken, as it
// was, from a phone that has never shown that it signs, by a session on a
// signed request that connected (Phone.SignedConnect, see
// markSignsWhenConnected): a server cannot take the signature off and go
// back to unsigned requests in its name. The phone signs its bye as well
// (see judgeBye), and the PC what it says about a session on the local
// network (lanSigned).

const (
	// connectSkew is how far a signed request's time may be from this PC's
	// clock. Both usually keep network time; a PC whose clock is further off
	// refuses the phone's requests through the server ("clock-skew") and
	// says so in the log.
	connectSkew = 2 * time.Minute

	// seenFor is how long the id of a session taken is remembered: longer
	// than a request for it could pass for fresh (its time may be up to
	// connectSkew ahead of this PC's clock).
	seenFor = 2*connectSkew + time.Minute

	// seenMax is the most session ids remembered at once: far more than
	// phones ask for in seenFor (the server lets a phone ask about once a
	// second).
	seenMax = 4096

	// maxModes is the most display sizes besides its own that a phone may
	// ask to have ready (it sends one: its screen turned the other way).
	// Each goes into the virtual display's list of modes, which has room
	// for few.
	maxModes = 8

	// maxPendingCandidates is the most of a phone's candidates kept until its
	// answer comes (Session.OnSignal): a phone has a few, and the server can
	// send a signed one again as often as it likes.
	maxPendingCandidates = 64
)

// connAuth is what checking requests for a session keeps: the session ids
// taken lately (take), the sessions whose phone signs its byes
// (noteSigned), and the gates for lines about refused requests: gate for
// those about the paired phones and their sessions (see refused),
// strangers for those about requests in the name of phones that are not
// paired (see refusedStranger).
type connAuth struct {
	mu     sync.Mutex
	seen   map[string]time.Time // session id → until when it is kept
	signed [8]string            // the latest sessions started on a signed request through the server
	next   int                  // where in signed the next goes

	gate, strangers logGate
}

// take reports whether a signed request's session id may be taken (ok), and
// keeps it for seenFor; seen is true when it was taken before. With seenMax
// ids kept that have not expired, none is taken.
func (c *connAuth) take(sid string, now time.Time) (ok, seen bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]time.Time{}
	}
	if until, had := c.seen[sid]; had && now.Before(until) {
		return false, true
	}
	if len(c.seen) >= seenMax {
		for k, until := range c.seen {
			if !now.Before(until) {
				delete(c.seen, k)
			}
		}
		if len(c.seen) >= seenMax {
			return false, false
		}
	}
	c.seen[sid] = now.Add(seenFor)
	return true, false
}

// noteSigned records that session sid starts on a signed request through
// the server: its phone signs its byes.
func (c *connAuth) noteSigned(sid string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.signed[c.next] = sid
	c.next = (c.next + 1) % len(c.signed)
}

// signedSession reports whether session sid started on a signed request
// through the server. Only the latest few are kept: there is one session
// at a time.
func (c *connAuth) signedSession(sid string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range c.signed {
		if s != "" && s == sid {
			return true
		}
	}
	return false
}

// refusal is why a request for a session is refused: code is what the
// phone is told (the reject's err), why what the log says.
type refusal struct {
	code, why string
}

// checkConnect decides on a request for session sid that came through the
// server: the phone's key and the options to go by, and whether the request
// was signed; or why it is refused. It does not start the session, and it
// does not yet note the phone as one that signs (markSignsWhenConnected
// does, once the session is connected).
func (a *Agent) checkConnect(sid string, r proto.ConnectReq, now time.Time) (*ecdsa.PublicKey, ConnectOpts, bool, *refusal) {
	pub, trusted := a.St.PhonePub(r.PhoneID, r.PhonePub)
	if !trusted {
		return nil, ConnectOpts{}, false, &refusal{"not-paired", "not paired"}
	}
	outer, auth, ok := splitConnectOpts(r.Opts)
	if !ok {
		return nil, ConnectOpts{}, false, &refusal{"bad-signature", "its signature cannot be read"}
	}
	if auth == nil {
		if a.St.PhoneSigns(r.PhoneID) {
			return nil, ConnectOpts{}, false, &refusal{"signature-required", "the request is not signed, and this phone signs its requests: a server that is not to be trusted, or an app gone back to a version from before protocol 9 (pairing the phone again lets it in unsigned)"}
		}
		return pub, capModes(outer), false, nil
	}
	if !proto.Verify(pub, proto.ConnectPayload(a.hostID(), sid, auth.TS, auth.O), auth.Sig) {
		return nil, ConnectOpts{}, false, &refusal{"bad-signature", "a bad signature"}
	}
	if off := now.Sub(time.UnixMilli(auth.TS)); off > connectSkew || off < -connectSkew {
		how := "behind"
		if off < 0 {
			off, how = -off, "ahead of"
		}
		return nil, ConnectOpts{}, false, &refusal{"clock-skew", fmt.Sprintf("its time is %v %s this PC's clock, more than %v: an old request sent again, or a clock that is wrong (set the time right on this PC, or on the phone)", off.Round(time.Second), how, connectSkew)}
	}
	switch ok, seen := a.auth.take(sid, now); {
	case seen:
		return nil, ConnectOpts{}, false, &refusal{"replayed", "a request taken before, sent again"}
	case !ok:
		return nil, ConnectOpts{}, false, &refusal{"busy", fmt.Sprintf("more than %d requests in %v", seenMax, seenFor)}
	}
	var opts ConnectOpts
	if json.Unmarshal([]byte(auth.O), &opts) != nil {
		return nil, ConnectOpts{}, false, &refusal{"bad-request", "its options cannot be read"}
	}
	a.auth.noteSigned(sid)
	return pub, capModes(opts), true, nil
}

// splitConnectOpts reads a connect's options: as they stand (what a PC from
// before protocol 9 goes by; options that cannot be read are none, as they
// always were), and the phone's signature, nil when there is none. ok is
// false when there is something under "auth" that is no signature.
func splitConnectOpts(raw json.RawMessage) (outer ConnectOpts, auth *proto.ConnectAuth, ok bool) {
	_ = json.Unmarshal(raw, &outer)
	var wrap struct {
		Auth json.RawMessage `json:"auth"`
	}
	if json.Unmarshal(raw, &wrap) != nil || len(wrap.Auth) == 0 || string(wrap.Auth) == "null" {
		return outer, nil, true
	}
	auth = new(proto.ConnectAuth)
	if json.Unmarshal(wrap.Auth, auth) != nil || auth.Sig == "" {
		return outer, nil, false
	}
	return outer, auth, true
}

// capModes keeps the first maxModes of the display sizes a phone asks to
// have ready.
func capModes(o ConnectOpts) ConnectOpts {
	if len(o.Modes) > maxModes {
		o.Modes = o.Modes[:maxModes]
	}
	return o
}

// signsPoll is how often markSignsWhenConnected looks whether its session
// is connected.
var signsPoll = 500 * time.Millisecond

// markSignsWhenConnected notes paired phone phoneID as one that signs its
// requests (noteSigns) once session s, which it asked for signed (through
// the server, or on the local network saying protocol 9), is connected;
// it returns then, or when s ends without having connected. Not at the
// request: a new version of the app's core is on trial until it has
// connected once (or stayed on its main screen a while), and the app goes
// back to the version before, which may be one from before protocol 9, when
// the new one crashes before that. Noted at the request, such a phone would
// then be refused through the server until paired again; noted here, about
// when the app keeps the new version for good (it does at "connected").
// Run it on a goroutine of its own; s nil is a session that did not start.
func (a *Agent) markSignsWhenConnected(s *Session, phoneID string) {
	if s == nil {
		return
	}
	t := time.NewTicker(signsPoll)
	defer t.Stop()
	for {
		ended := s.closed() // first: a session that connected and then ended still counts
		s.mu.Lock()
		ok := s.connected
		s.mu.Unlock()
		if ok {
			a.noteSigns(phoneID)
			return
		}
		if ended {
			return
		}
		select {
		case <-s.done:
		case <-t.C:
		}
	}
}

// noteSigns records that paired phone phoneID signs its requests
// (Phone.SignedConnect).
func (a *Agent) noteSigns(phoneID string) {
	if a.St.PhoneSigns(phoneID) {
		return
	}
	switch changed, err := a.St.MarkSigns(phoneID); {
	case err != nil:
		a.Log.Printf("session: phone %s signs its requests, but noting that failed (tried again next time): %v", logSafe(phoneID, 64), err)
	case changed:
		a.Log.Printf("session: phone %s signs its requests (protocol 9): from now on one through the server without its signature is refused", logSafe(phoneID, 64))
	}
}

// byeVerdict is what a bye through the server means for its session.
type byeVerdict int

const (
	byeLeft byeVerdict = iota // the phone left: the display is kept a while for it
	byeEnd                    // the phone ended the session ("end"): the display goes back at once
	byeLink                   // no more than that the phone's link to the server may be gone (Session.signalingLost)
)

// judgeBye says what a bye through the server means: signedSession is
// whether its session started on a signed request (the phone then signs its
// byes too), signed whether this bye carries the phone's signature. A bye
// the server makes itself ("peer-gone": it lost the phone's connection)
// carries none, and never meant more than that; from a phone that signs,
// neither does any bye without its signature.
func judgeBye(signedSession, signed bool, err string) byeVerdict {
	switch {
	case err == "peer-gone" || (signedSession && !signed):
		return byeLink
	case err == "end":
		return byeEnd
	}
	return byeLeft
}

// serverBye takes a bye that came through the server for session s. The
// session is ended on a goroutine of its own, not on serve's worker:
// taking it apart waits for its encoder and its connection, and what comes
// after it (a signal, the phone's next request) need not wait for that. A
// CloseWith of the same session meanwhile, such as a new session's
// replacing it, waits for this one (sync.Once): no longer than that, as the
// display goes idle, and the desktop icons go back, on their own (see
// releaseDisplay).
func (a *Agent) serverBye(s *Session, m proto.Msg) {
	signedSession := a.auth.signedSession(s.sid)
	signed := signedSession && proto.Verify(s.phonePub, proto.ByePayload(m.Sid, m.Err), signatureIn(m.D))
	v := judgeBye(signedSession, signed, m.Err)
	if v == byeLink && m.Err != "peer-gone" {
		a.refused("bye:"+s.sid, "session %s: a bye (%q) without the phone's signature, taken for no more than the loss of its link to the server", s.sid, logSafe(m.Err, 64))
	}
	switch v {
	case byeEnd:
		go s.CloseWith("ended on phone", 0)
	case byeLink:
		go s.signalingLost("the phone's connection to the server")
	default:
		go s.CloseWith("phone left", displayGrace)
	}
}

// firstAnswer reports whether the phone's answer (its signature checked)
// is the first for session s, and notes when it came. A signal can come
// again, as often as the server likes: a second answer to the one offer
// would only make WebRTC refuse it, and the session end over it, so it is
// dropped, with a line in the log as the gate lets it (Session.OnSignal).
func (s *Session) firstAnswer(now time.Time) bool {
	s.mu.Lock()
	again := s.remoteSet
	if !again {
		s.tAnswer = now.Sub(s.t0)
	}
	s.mu.Unlock()
	if again {
		if ok, note := s.a.auth.gate.pass("answer:"+s.sid, now); ok {
			s.log.Printf("dropped an answer sent again%s", note)
		}
	}
	return !again
}

// holdCandidate keeps a candidate of the phone's (its signature checked)
// for when its answer is set, and reports whether it did (false: the answer
// is set, the candidate goes in now). No more than maxPendingCandidates are
// kept: more are the same ones sent again.
func (s *Session) holdCandidate(c webrtc.ICECandidateInit) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.remoteSet {
		return false
	}
	if len(s.pending) < maxPendingCandidates {
		s.pending = append(s.pending, c)
	}
	return true
}

// signatureIn is the signature a message carries in its D (proto.Signed),
// "" when it carries none.
func signatureIn(d json.RawMessage) string {
	var s proto.Signed
	if len(d) == 0 || json.Unmarshal(d, &s) != nil {
		return ""
	}
	return s.Sig
}

// lanSigned is m as this PC sends it to a phone on the local network
// (hostID: this PC's ID). What it says about a session itself (accept,
// reject, bye, error) carries its signature over proto.LanCtlPayload in D,
// from protocol 9 on: anyone on the network can write into the phone's
// link, and a phone that knows this PC signs takes no such word without it
// (Lan.kt). A phone from before takes no notice of it. Signals are signed
// already, end to end.
func (a *Agent) lanSigned(hostID string, m proto.Msg) proto.Msg {
	switch m.T {
	case proto.TAccept, proto.TReject, proto.TBye, proto.TError:
	default:
		return m
	}
	m.Err = asJSONReads(m.Err) // the signature is over what the phone reads
	sig, err := proto.Sign(a.St.Key, proto.LanCtlPayload(hostID, m.Sid, m.T, m.Err))
	if err != nil {
		return m
	}
	d := map[string]json.RawMessage{}
	if len(m.D) > 0 && json.Unmarshal(m.D, &d) != nil {
		d = map[string]json.RawMessage{} // no word of this PC's has a D that is no object
	}
	d["sig"], _ = json.Marshal(sig)
	m.D, _ = json.Marshal(d)
	return m
}

// asJSONReads is s as a peer reads it out of JSON, which has no room for
// what is not UTF-8: each byte of that becomes U+FFFD.
func asJSONReads(s string) string {
	if utf8.ValidString(s) {
		return s
	}
	b, _ := json.Marshal(s)
	var out string
	_ = json.Unmarshal(b, &out)
	return out
}

// Lines about what anyone can make the host do (a request through the
// server in any phone's name, a bye or a signal with a bad signature) go
// into the log sparingly: a line a minute for each thing they are about (a
// phone, a session), and refusalLines a minute in all, for each of two
// gates (connAuth). The next line that goes in says how many were left
// out. Otherwise a flood through the server would fill the log (it is cut
// at 8 MB) with nothing but these. Requests in the name of phones that are
// not paired have a gate of their own: anyone who can reach the server can
// send them, each in the name of a phone of their making, about one a
// second from an address (more through an older server), and they would
// use up the lines of each minute before one about the user's own phone
// came (its request refused for the PC's clock, say). Lines about the
// paired phones and their sessions are few by themselves: there are few of
// them, and few sessions.
const (
	refusalLines = 20
	refusalKeys  = 256
)

// logGate counts the lines of the kind above (see pass).
type logGate struct {
	mu     sync.Mutex
	keys   map[string]*gateKey
	minute time.Time // when the minute counted in lines began
	lines  int       // lines that went in since
	others int       // lines left out that no key counts
}

type gateKey struct {
	at      time.Time // when a line for it last went in
	skipped int       // lines for it left out since
}

// pass reports whether a line about key goes into the log now; when it
// does, note is what to add to it about the lines left out before it.
func (g *logGate) pass(key string, now time.Time) (ok bool, note string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.keys == nil {
		g.keys = map[string]*gateKey{}
	}
	k := g.keys[key]
	if k != nil && now.Sub(k.at) < time.Minute {
		k.skipped++
		return false, ""
	}
	if now.Sub(g.minute) >= time.Minute {
		g.minute, g.lines = now, 0
	}
	if g.lines >= refusalLines {
		if k != nil {
			k.skipped++
		} else {
			g.others++
		}
		return false, ""
	}
	if k == nil {
		if len(g.keys) >= refusalKeys {
			for name, e := range g.keys {
				if now.Sub(e.at) >= time.Minute {
					g.others += e.skipped
					delete(g.keys, name)
				}
			}
		}
		if len(g.keys) >= refusalKeys {
			g.others++
			return false, ""
		}
		k = &gateKey{}
		g.keys[key] = k
	}
	switch {
	case k.skipped > 0 && g.others > 0:
		note = fmt.Sprintf(" (left out of the log before this line: %d more like it since %s, and %d others)", k.skipped, k.at.Format("15:04:05"), g.others)
	case k.skipped > 0:
		note = fmt.Sprintf(" (and %d more like it since %s, left out of the log)", k.skipped, k.at.Format("15:04:05"))
	case g.others > 0:
		note = fmt.Sprintf(" (%d lines like it about others were left out of the log before this one)", g.others)
	}
	k.at, k.skipped, g.others = now, 0, 0
	g.lines++
	return true, note
}

// refused puts a line about something anyone can make the host do into the
// log (format and args as for Printf; peer strings through logSafe), as
// the gate lets it: key is what it is about, a paired phone or a session.
func (a *Agent) refused(key, format string, args ...any) {
	a.gated(&a.auth.gate, key, format, args...)
}

// refusedStranger is refused for a line about a request in the name of a
// phone that is not paired, which goes through a gate of its own: however
// many such come, the lines about the paired phones still go in.
func (a *Agent) refusedStranger(key, format string, args ...any) {
	a.gated(&a.auth.strangers, key, format, args...)
}

func (a *Agent) gated(g *logGate, key, format string, args ...any) {
	if ok, note := g.pass(key, time.Now()); ok {
		a.Log.Print(fmt.Sprintf(format, args...) + note)
	}
}
