//go:build windows

package host

import (
	"context"
	"crypto/ecdsa"
	"crypto/rand"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"math/big"
	mrand "math/rand/v2"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"palmdesk/internal/netbind"
	"palmdesk/internal/pake"
	"palmdesk/internal/proto"
	"palmdesk/internal/sigclient"
	"palmdesk/internal/win"
)

// ControlAddr is the loopback address of the host's local control API.
const ControlAddr = "127.0.0.1:47391"

// displayGrace is how long the phone-sized display stays up after a phone
// goes away, so coming back (reopening the app, a network hiccup) needs no
// display change and no window shuffling.
const displayGrace = 30 * time.Minute

// Agent keeps the host registered with the server, handles pairing and runs
// at most one phone session at a time.
type Agent struct {
	St    *Store
	VD    *win.VirtualDisplay
	Log   *log.Logger
	Token string // bearer token for the control API

	mu        sync.Mutex
	sig       *sigclient.Client
	id        string
	ice       []proto.ICEServer
	iface     netbind.Iface
	pairCode  string // the nine digits shown: three the server finds this PC by, six only a phone learns (see proto.PairOpen)
	pairUntil time.Time
	pairTries int                    // phones that began a pairing with this code
	pairWait  map[string]pairPending // phones whose confirmation is awaited, by id
	pairOpens []*pairOpen            // pair-opens sent on the server connection, not answered yet, oldest first
	pairMu    sync.Mutex             // held while a pair-open goes out (see sendPairOpen); not with mu held
	sess      *Session
	connected bool
	lan       *lanServer
	wnet      *netbind.Net // WebRTC's view of the network interface, built once (it takes ~0.2 s)
	wnetFor   string

	dmu     sync.Mutex
	lease   *lease
	desk    *win.DesktopLayout // desktop icons as they were before a phone took the desktop
	fitGen  atomic.Uint64      // which arranging of the icons is the current one (see fitDesktop)
	standby *standby           // an encoder keeping the picture ready after a phone left
	// goingIdle (under dmu) counts the displays let go of that idleDisplay
	// has not turned off yet: until then the display may still be the
	// phone's, and the icons do not go back (see deskIdleLocked).
	goingIdle int
	// deskAfterIdle (under dmu): desk goes back once the display is idle
	// again, not before: turning it off failed, and it may still be the
	// phone's (see offDeskLocked and IdleDisplay).
	deskAfterIdle bool
	// deskFile keeps desk while a phone has the desktop, so that it
	// survives a crash of the host (desktopFile(); none in tests).
	deskFile string

	// startMu is held through startSession, from ending the session before to
	// registering the new one. Two connects at once (one on the local network,
	// one through the server) each ended the session before and started one of
	// their own: the one not registered ran on where nothing ended it, and as
	// it ended by itself it took the display, and its keeping on, from under
	// the other.
	startMu sync.Mutex
	// screenMu orders the sessions' turning on and off of what the display
	// does for a phone (see Session.screen).
	screenMu sync.Mutex

	restoreGen atomic.Uint64 // which putting back of the icons is the current one (see restoreDesktop)
	restoring  pending       // the putting back of the icons on its way (see restoreSoon)
	idling     pending       // the display's going back to idle on its way (see idleSoonLocked)

	cat *catalog

	auth connAuth // checking requests for a session, and the log lines about refused ones (connauth.go)

	notAllowedSaid atomic.Bool // the log has said that the server does not let this PC in (see refusedByServer)
}

// desktopFile keeps the desktop icon layout while a phone uses the desktop,
// so it survives a crash of the host.
func desktopFile() string { return filepath.Join(DataDir, "desktop.json") }

// PhoneIconSize is how large the desktop's icons may get on a phone's
// screen: Windows' "large icons". At the scaling a phone asks for by itself
// that is about the size of the phone's own app icons (9 mm), four of them
// across a folded phone.
const PhoneIconSize = 96

// iconCap is the largest size the desktop's icons are given on a phone:
// PhoneIconSize, or the user's own size where theirs are larger still. It
// used to be the user's own size, which is one chosen for a monitor: on an
// unfolded phone a desktop full of small icons then filled a third of the
// screen, at 3 mm each. Call with dmu held.
func (a *Agent) iconCap() int32 {
	size := int32(PhoneIconSize)
	if d := a.desk; d != nil && d.Mode == 1 && d.Size > size { // icons, at the user's size
		size = d.Size
	}
	return size
}

// fitDesktop arranges the desktop icons for the phone's screen, once the
// display change has settled: as large as they all fit, up to size, and
// spread over the whole screen. gen is this arranging's number: when the
// display has changed again since (a phone folded and unfolded, turned
// there and back), a later one is on its way with the screen as it is now,
// and this one stops. Without that its second pass put the icons where the
// screen before last had room (2026-12-05: more than half of the icons off
// screen after turning there and back). It stops as well when the screen
// is no longer the one it was started for (mon): on 2026-12-06 an
// arranging for the folded screen, begun while the display was already
// changing to another size, was carried out on that one, a second before
// its own.
func (a *Agent) fitDesktop(mon win.Monitor, size int32, gen uint64) {
	look := func() (string, bool) {
		if a.fitGen.Load() != gen {
			return "", false
		}
		// The room for icons as it is now: the taskbar takes its new height
		// a moment after the scaling changed.
		m, ok := win.MonitorOf(mon.Device)
		if !ok || m.Rect != mon.Rect {
			return "", false
		}
		what, err := win.FitDesktop(m.Work, size)
		if err != nil {
			a.Log.Printf("desktop icons: %v", err)
			return "", false
		}
		return what, true
	}
	time.Sleep(800 * time.Millisecond)
	first, ok := look()
	if ok {
		a.Log.Printf("desktop icons: %s", first)
	}
	// After a change of scaling Explorer may still be on the old one at
	// first (its grid then is too coarse): look once more a bit later.
	// Nothing is touched then when all is as it was left.
	time.Sleep(2500 * time.Millisecond)
	if again, ok2 := look(); ok2 && again != first {
		if ok {
			a.Log.Printf("desktop icons, again: %s", again)
		} else {
			a.Log.Printf("desktop icons: %s", again)
		}
	}
}

// refitDesktop has the icons arranged for the display a phone has, as it
// is now: after it took a new size, and after its scaling alone changed
// (the icons are then larger or smaller on the same screen, and Explorer
// keeps the grid they had). Call with dmu held.
func (a *Agent) refitDesktop() {
	if l := a.lease; l != nil && a.desk != nil && a.VD.Headless() {
		go a.fitDesktop(l.mon, a.iconCap(), a.fitGen.Add(1))
	}
}

// restoreDesktop puts the desktop icons back as they were (d is a.desk),
// unless a phone has taken the desktop again meanwhile, or the display is
// not idle yet (see deskIdleLocked). Until they are back a.desk keeps them:
// a session that starts in between must not take the desktop as it finds
// it, arranged for a phone, for the user's own (it did, 2026-12-05, when a
// phone reconnected within a second of the host starting); the icons then
// go back when that session's display is given up.
// When Explorer cannot take them yet (the host starts with the user's
// logon, maybe before the desktop is up), it is asked again in the
// background after 1, 2, 4 ... seconds, for about two minutes.
func (a *Agent) restoreDesktop(d *win.DesktopLayout) {
	time.Sleep(800 * time.Millisecond)
	gen := a.restoreGen.Add(1) // the retries of an earlier restore stop
	done, err := a.putDesktopBack(d, 0)
	if done {
		return
	}
	a.Log.Printf("desktop icons: restore: %v (trying again for two minutes)", err)
	go func() {
		for wait := time.Second; ; wait *= 2 {
			time.Sleep(wait)
			if a.restoreGen.Load() != gen {
				return
			}
			done, err := a.putDesktopBack(d, gen)
			if done {
				return
			}
			if wait >= 64*time.Second {
				a.Log.Printf("desktop icons: restore: %v (giving up for now: they go back after a phone's next session, or when the host starts again)", err)
				return
			}
		}
	}()
}

// restoreSettle is how long after Explorer first takes the icons, having
// just made the desktop, they are put back once more: it may still have
// been listing them, and one not in its list yet stays where it is.
const restoreSettle = 5 * time.Second

// putDesktopBack is one try of restoreDesktop. It reports whether there is
// nothing more to do: the icons are back, or not to go back now (a phone
// has the desktop, or had it and it is not idle yet, they went back
// meanwhile, or a newer restore has them: each has them put back later, or
// they are). gen is a retry's restore (0 for a first try): Explorer could
// not take the icons a moment ago, so they are put back twice,
// restoreSettle apart, before the layout is let go of.
func (a *Agent) putDesktopBack(d *win.DesktopLayout, gen uint64) (bool, error) {
	turn := func() (uint64, bool) {
		a.dmu.Lock()
		defer a.dmu.Unlock()
		return a.restoreTurnLocked(d, gen)
	}
	mine, ok := turn()
	if !ok {
		return true, nil
	}
	if err := d.Restore(); err != nil {
		return false, err
	}
	if gen != 0 {
		time.Sleep(restoreSettle)
		if mine, ok = turn(); !ok {
			return true, nil
		}
		if err := d.Restore(); err != nil {
			return false, err
		}
	}
	a.dmu.Lock()
	a.restoreDoneLocked(d, mine)
	a.dmu.Unlock()
	a.Log.Printf("desktop icons: restored %d positions", len(d.Items))
	return true, nil
}

// deskIdleLocked reports, with dmu held, whether the display is idle as far
// as the desktop icons go: no phone has it, none that a phone had is being
// let go of (goingIdle), and the idle policy took when it was last applied
// (deskAfterIdle). Only then are the icons put back: before, they would go
// onto a phone's screen.
func (a *Agent) deskIdleLocked() bool {
	return a.lease == nil && a.goingIdle == 0 && !a.deskAfterIdle
}

// restoreTurnLocked is putDesktopBack's look, with dmu held, whether layout
// d goes back now (ok), and when it does, the number of this arranging of
// the icons (see fitDesktop), at which an arranging for a phone still on
// its way stops. Under dmu, as a session takes the display and has the
// icons arranged under it (see acquireDisplay and refitDesktop): an
// arranging for one that takes it after this look is a newer one, which is
// not stopped by this and runs after the icons are back (on the same thread,
// see win.FitDesktop); this putting back then keeps the layout (see
// restoreDoneLocked). They do not go back while the display is not idle
// (deskIdleLocked), when they went back meanwhile (a.desk is no longer d),
// or when a newer restore has them (gen, see restoreDesktop).
func (a *Agent) restoreTurnLocked(d *win.DesktopLayout, gen uint64) (mine uint64, ok bool) {
	if !a.deskIdleLocked() || a.desk != d || (gen != 0 && a.restoreGen.Load() != gen) {
		return 0, false
	}
	return a.fitGen.Add(1), true
}

// restoreDoneLocked lets go of layout d, which an arranging numbered mine
// put back (see restoreTurnLocked), with dmu held, and reports whether it
// did. It does not when the arranging of the icons has moved on since: a
// session took the display meanwhile, and its arranging of them for its
// phone, looked at before this putting back ended, may still be queued
// behind it on Explorer's thread, which carries it out without looking
// again (see win.FitDesktop); or another putting back has begun. The layout
// is kept then, for the putting back that follows (that session's, once
// its display is idle again, or the other one): every arranging that moves
// fitGen on is followed by one. Without this, the icons were left arranged
// for a phone, and the layout lost.
func (a *Agent) restoreDoneLocked(d *win.DesktopLayout, mine uint64) bool {
	if !a.deskIdleLocked() || a.desk != d || a.fitGen.Load() != mine {
		return false
	}
	a.desk = nil
	if a.deskFile != "" {
		_ = os.Remove(a.deskFile)
	}
	return true
}

// lease is the phone-sized display, kept between sessions for a while.
type lease struct {
	w, h, scale int
	hz          int // the refresh rate the display runs at
	asked       int // the refresh rate it was set up for (rateFor): more than hz where the PC gives no more
	mon         win.Monitor
	places      *win.Placements
	inUse       bool
	owner       *Session // the session that uses it, while inUse: only that one gives it back
	timer       *time.Timer
}

// rateServes reports whether a display set up for the refresh rate asked
// (rateFor), which runs at got Hz, serves a phone that asks for want: it
// runs at that rate, or it was set up for it and the PC gave no more than
// got (setting it up again would give no more either, and costs a mode
// change and the picture kept ready), or neither wants more than 60.
func rateServes(asked, got, want int) bool {
	return want == asked || want == got || (want <= 60 && got <= 60)
}

func NewAgent(st *Store, vd *win.VirtualDisplay, lg *log.Logger) *Agent {
	return &Agent{St: st, VD: vd, Log: lg, deskFile: desktopFile(), cat: newCatalog(filepath.Join(st.dir, "icons"), lg)}
}

func (a *Agent) Run(ctx context.Context) {
	if d, err := win.LoadDesktopLayout(a.deskFile); err == nil {
		// The host stopped while a phone had the desktop: these are the icons
		// as they were before. They go back once the display is idle (see
		// IdleDisplay): at once when the display's start made it so, or once
		// it can be made so (it cannot while the PC is locked, say, and the
		// display may still be as the phone had it); or, when a phone
		// connects first, after it. (As soon as Explorer takes them: see
		// restoreDesktop.)
		a.dmu.Lock()
		a.desk, a.deskAfterIdle = d, true
		a.dmu.Unlock()
		go func() {
			if a.IdleDisplay() != nil {
				a.Log.Printf("desktop icons: put back once the display is idle")
			}
		}()
	}
	go func() {
		// Read the app list once the PC has settled, so the first app panel
		// opens at once.
		select {
		case <-time.After(20 * time.Second):
			a.cat.refresh()
		case <-ctx.Done():
		}
	}()
	backoff := time.Second
	unset := false // the server's settings are missing, and the log has said so
	for ctx.Err() == nil {
		iface, ierr := netbind.Find(a.St.Cfg.Interface)
		cfg := sigclient.Config{URL: a.St.Cfg.Server, Pin: a.St.Cfg.Pin, Role: proto.RoleHost, Name: a.St.Cfg.Name, Key: a.St.Key}
		if ierr == nil {
			cfg.Dial = iface.DialContext
			// Phones at home connect directly, server or not.
			a.mu.Lock()
			a.iface = iface
			a.mu.Unlock()
			a.listenLAN(iface.V4)
			go a.webrtcNet(iface)
		} else {
			a.Log.Printf("network: %v (falling back to default routing)", ierr)
		}
		if err := cfg.Check(); err != nil {
			// A new installation whose build names no server (see
			// DefaultServer), or a server without the pin of its
			// certificate: anyone on the way could pose as that one.
			if !unset {
				unset = true
				what := err.Error()
				if cfg.URL == "" {
					what = "none set"
				}
				a.Log.Printf(`server: %s, so the host does not connect: put "server" (wss://HOST:PORT/ws) and "pin" (what palmdesk-server -print-pin says) into %s and start the host again`, what, filepath.Join(DataDir, "config.json"))
			}
			if !sleepCtx(ctx, 30*time.Second) {
				return
			}
			continue
		}
		c, err := sigclient.Dial(ctx, cfg)
		if err != nil {
			if ctx.Err() != nil {
				return // the host stops
			}
			wait := withJitter(backoff)
			// err may hold what the server said (sigclient quotes it): one line all the same.
			a.Log.Printf("server: %s; retrying in %v", logSafe(err.Error(), 400), wait)
			a.refusedByServer(err)
			if !sleepCtx(ctx, wait) {
				return
			}
			backoff = min(2*backoff, 30*time.Second)
			continue
		}
		up := time.Now()
		a.mu.Lock()
		a.sig, a.id, a.ice, a.iface, a.connected = c, c.ID, c.ICE, iface, true
		a.mu.Unlock()
		a.Log.Printf("server: connected as %s via %s (%v %v)", c.ID, iface.Name, iface.V4, iface.V6)
		if c.WelcomeID != c.ID {
			a.Log.Printf("server: its welcome named this PC %s: a server that is wrong, or not the real one", logSafe(c.WelcomeID, 64))
		}
		a.resendPairOpen()
		stopped := a.serve(ctx, c)
		a.mu.Lock()
		a.sig, a.connected, a.pairOpens = nil, false, nil
		a.mu.Unlock()
		if stopped {
			a.Log.Printf("server: disconnected (the host stops)")
			return
		}
		lasted := time.Since(up)
		a.Log.Printf("server: disconnected after %v: %v", lasted.Round(time.Second), c.Err())
		if lasted >= serverSettled {
			backoff = time.Second // back at once
			continue
		}
		// Dropped soon after it was made (another PC with this one's key,
		// which the server takes in this one's place, or a server that does
		// not want it): not straight back, again and again.
		wait := withJitter(backoff)
		a.Log.Printf("server: reconnecting in %v", wait)
		if !sleepCtx(ctx, wait) {
			return
		}
		backoff = min(2*backoff, 30*time.Second)
	}
}

// serverSettled is how long a connection to the server must have lasted
// for the host to reconnect at once when it drops.
const serverSettled = 10 * time.Second

// refusedByServer says in the log, once a run, what to do when the server
// does not let this PC in (err is what connecting to it came to): a server
// with a list of the PCs it takes (its hosts file) that does not list this
// one, as when a second PC is added to a server that has a list. This PC's
// ID is what gets it in, and the line about each refusal names none.
func (a *Agent) refusedByServer(err error) {
	if !notAllowed(err) || a.notAllowedSaid.Swap(true) {
		return
	}
	a.Log.Printf("server: it does not let this PC in (host-not-allowed): add this PC's id %s to the server's list of PCs, the file hosts in its data folder (/var/lib/palmdesk by default; an id a line), and restart the server, which reads the list as it starts (this host keeps trying meanwhile)", a.hostID())
}

// notAllowed reports whether err, what connecting to the server came to,
// is the server's word that it does not let this PC in (sigclient quotes
// what the server says).
func notAllowed(err error) bool {
	return err != nil && strings.Contains(err.Error(), `"host-not-allowed"`)
}

// sessionBacklog is how much of what the server says about sessions may
// wait for serve's worker: far more than comes while a session starts (a
// phone's request, its bye when it gives up waiting), and few enough that a
// server that floods it holds up no more than that (serve then waits for
// room).
const sessionBacklog = 64

// serve handles what the server sends on c until the connection ends, or
// until ctx is done (it then closes the connection and reports true).
//
// What is about a session (a request for one, a signal, a bye) is carried
// out by a worker of serve's own, one thing after another in the order it
// came. Starting a session waits for the one before it to end (see
// startSession): its encoder and its connection closing (the display goes
// idle, and the desktop icons go back, on their own: see releaseDisplay),
// and meanwhile the rest goes on here: a pairing, the server's answers to
// pair-opens, an unpairing. A signal or a bye for a session that is being
// started waits behind its request, and finds the session made. serve
// returns once the worker has carried out what it had, so that what comes
// on the next connection comes after it.
func (a *Agent) serve(ctx context.Context, c *sigclient.Client) bool {
	work := make(chan func(), sessionBacklog)
	worked := make(chan struct{})
	go func() {
		defer close(worked)
		for job := range work {
			job()
		}
	}()
	defer func() {
		close(work)
		<-worked
	}()
	later := func(job func()) {
		select {
		case work <- job:
		case <-ctx.Done(): // the host stops: nothing more is started
		}
	}
	for {
		select {
		case m, ok := <-c.Messages():
			if !ok {
				return false
			}
			// A session's id goes into the log, and begins each of its lines
			// there: one not of the kind phones make is nobody's session.
			if m.Sid == "" || validSid(m.Sid) {
				a.handleWith(m, c.Done(), later)
			}
		case <-ctx.Done():
			c.Close()
			return true
		}
	}
}

// sleepCtx waits d; it reports false when ctx was done first.
func sleepCtx(ctx context.Context, d time.Duration) bool {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// withJitter is d and up to half as much again, at random, so that waits
// to reconnect do not fall in step.
func withJitter(d time.Duration) time.Duration {
	return (d + mrand.N(d/2+1)).Round(time.Millisecond)
}

// webrtcNet is WebRTC's network for the interface: made once and kept, as
// listing Windows' network adapters takes a fifth of a second.
func (a *Agent) webrtcNet(f netbind.Iface) *netbind.Net {
	key := fmt.Sprint(f.Name, f.V4, f.V6)
	a.mu.Lock()
	if a.wnet != nil && a.wnetFor == key {
		n := a.wnet
		a.mu.Unlock()
		return n
	}
	a.mu.Unlock()
	n, err := netbind.NewNet(f)
	if err != nil {
		return nil
	}
	a.mu.Lock()
	a.wnet, a.wnetFor = n, key
	a.mu.Unlock()
	return n
}

func (a *Agent) send(m proto.Msg) error {
	a.mu.Lock()
	c := a.sig
	a.mu.Unlock()
	if c == nil {
		return errors.New("not connected to server")
	}
	return c.Send(m)
}

// A pairing code is nine digits. The server is told the first three, by
// which it finds this PC for a phone; the other six never leave the PC
// except on its screen. A phone proves that it knows all nine, and this PC
// proves the same to the phone, with a key exchange (internal/pake) that
// also covers both sides' long-term public keys: the server, which carries
// the messages, cannot pair a phone of its own or swap a key without
// guessing six digits, and each guess is one of pairMaxTries attempts.
// (Until 2026-12-06 the whole code went through the server.)
const (
	pairRoute    = 3
	pairDigits   = 9
	pairMaxTries = 5
)

// pairPending is a phone that began a pairing: it is trusted when its
// confirmation is what the exchange with it made it.
type pairPending struct {
	phone Phone
	want  []byte
	until time.Time
	// The phone's part of the exchange and this PC's answer to it (base64),
	// for the same claim coming again (see pairBegin).
	x, y, mac string
}

// The server answers each pair-open: with a pair-open when it took the
// code, or an error, "code-taken" when another PC has a code that begins
// with the same digits (each three digits find one PC). The answers come in
// the order the pair-opens went out.
const (
	pairAnswerMax = 30 * time.Second // a pair-open not answered by then never is
	pairOpenTries = 4                // codes OpenPairing tries while the digits are taken
)

var pairAnswerWait = 3 * time.Second // what OpenPairing waits for an answer (a var for the tests)

// pairOpen is a pair-open sent on the connection to the server, waiting
// for the server's answer.
type pairOpen struct {
	code   string
	at     time.Time
	answer chan string // the answer ("" when the server took the code, or its error); nil when nobody waits
}

// OpenPairing publishes a fresh pairing code valid for 10 minutes.
func (a *Agent) OpenPairing() (string, time.Time, error) {
	code, until, _, err := a.openPairing(a.sendPairOpen)
	return code, until, err
}

// openPairing is OpenPairing, sending the pair-opens with send; besides
// the code and until when it is open it returns a warning for whoever
// opened it. When the server says that the code's first digits are taken,
// it tries another code; when the server does not answer in time, the code
// stands, with the warning. Without a server connection the code is open
// all the same, and goes to the server once the connection is back (Run).
// While phones.json is damaged no code is opened, and the error says why:
// a phone paired then could not be saved, and would hear so only at the
// last step of its pairing.
func (a *Agent) openPairing(send func(code string, ttl int, wait bool) (*pairOpen, error)) (string, time.Time, string, error) {
	if err := a.St.PhonesDamaged(); err != nil {
		a.Log.Printf("pairing: no code open: %v", err)
		return "", time.Time{}, "", err
	}
	taken := map[string]bool{}
	code := ""
	for try := 1; ; try++ {
		for code == "" || taken[code[:pairRoute]] {
			n, err := rand.Int(rand.Reader, big.NewInt(1_000_000_000))
			if err != nil {
				return "", time.Time{}, "", err
			}
			code = fmt.Sprintf("%09d", n.Int64())
		}
		until := time.Now().Add(10 * time.Minute)
		a.mu.Lock()
		a.pairCode, a.pairUntil, a.pairTries, a.pairWait = code, until, 0, map[string]pairPending{}
		a.mu.Unlock()
		p, err := send(code, 600, true)
		if err != nil {
			return code, until, "", err
		}
		answer, ok := a.awaitPairAnswer(p)
		switch {
		case !ok:
			a.Log.Printf("pairing: code open until %s, but the server has not confirmed it (in %v)", until.Format("15:04:05"), pairAnswerWait)
			return code, until, "the server has not confirmed the code yet: if the phone does not take it, open a new one", nil
		case answer == "":
			a.Log.Printf("pairing: code open until %s", until.Format("15:04:05"))
			return code, until, "", nil
		case answer == "code-taken" && try < pairOpenTries:
			a.Log.Printf("pairing: another PC on the server has a code that begins with the same digits: taking another code")
			taken[code[:pairRoute]] = true
		default:
			a.mu.Lock()
			if a.pairCode == code {
				a.pairCode, a.pairWait = "", nil
			}
			a.mu.Unlock()
			if answer == "code-taken" {
				answer = fmt.Sprintf("other PCs on the server have codes that begin with the digits of %d codes tried; try again", pairOpenTries)
			}
			a.Log.Printf("pairing: no code open: %s", answer)
			return "", time.Time{}, "", fmt.Errorf("server: %s", answer)
		}
	}
}

// sendPairOpen tells the server the first digits of code, by which it finds
// this PC for a phone. Its answer goes to the pair-open returned (see
// pairAnswered), which gets a channel for it when someone waits for it.
func (a *Agent) sendPairOpen(code string, ttl int, wait bool) (*pairOpen, error) {
	a.pairMu.Lock()
	defer a.pairMu.Unlock()
	return a.pairOpenLocked(code, ttl, wait)
}

// resendPairOpen tells the server, on a connection just made, the code that
// is open, if one is. The code is read under pairMu: a newer one that
// OpenPairing sends meanwhile goes out after it, not before (the server
// keeps the last a PC sent).
func (a *Agent) resendPairOpen() {
	a.pairMu.Lock()
	defer a.pairMu.Unlock()
	a.mu.Lock()
	code, until := a.pairCode, a.pairUntil
	a.mu.Unlock()
	if len(code) == pairDigits && time.Now().Before(until) {
		_, _ = a.pairOpenLocked(code, max(1, int(time.Until(until).Seconds())), false)
	}
}

// pairOpenLocked is sendPairOpen, with pairMu held: under it a.pairOpens is
// in the order of the connection.
func (a *Agent) pairOpenLocked(code string, ttl int, wait bool) (*pairOpen, error) {
	p := &pairOpen{code: code, at: time.Now()}
	if wait {
		p.answer = make(chan string, 1)
	}
	a.mu.Lock()
	c := a.sig
	if c != nil {
		a.pairOpens = append(a.pairOpens, p)
	}
	a.mu.Unlock()
	if c == nil {
		return nil, errors.New("not connected to server")
	}
	return p, c.Send(proto.New(proto.TPairOpen, proto.PairOpen{Code: code[:pairRoute], TTL: ttl}))
}

// awaitPairAnswer waits up to pairAnswerWait for the server's answer to p.
func (a *Agent) awaitPairAnswer(p *pairOpen) (string, bool) {
	ch := p.answer
	t := time.NewTimer(pairAnswerWait)
	defer t.Stop()
	select {
	case s := <-ch:
		return s, true
	case <-t.C:
	}
	// Too late: an answer still to come is nobody's (pairAnswered logs it).
	a.mu.Lock()
	defer a.mu.Unlock()
	p.answer = nil
	select {
	case s := <-ch: // it came just now
		return s, true
	default:
		return "", false
	}
}

// pairAnswered takes the server's answer to the oldest pair-open still
// waiting for one: "" when the server took the code, or its error. It goes
// to OpenPairing when that waits for it; otherwise (the code sent again
// after a reconnect, an answer that came too late) a code whose digits are
// taken is closed, as the server will not find this PC by it.
func (a *Agent) pairAnswered(answer string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	var p *pairOpen
	for p == nil && len(a.pairOpens) > 0 {
		p = a.pairOpens[0]
		a.pairOpens = a.pairOpens[1:]
		if time.Since(p.at) > pairAnswerMax {
			p = nil
		}
	}
	switch {
	case p != nil && p.answer != nil:
		p.answer <- answer // its one answer (it is off the list), into a buffer of one
	case answer == "":
	case p != nil && p.code == a.pairCode:
		a.pairCode, a.pairWait = "", nil
		a.Log.Printf("pairing: the server did not take the open code (%s): open a new one", answer)
	default:
		a.Log.Printf("pairing: the server did not take a code (%s)", answer)
	}
}

// pairBegin answers a phone that began a pairing: this PC's part of the
// key exchange and its confirmation, or why not.
func (a *Agent) pairBegin(p proto.PairRequest) proto.PairResult {
	res := proto.PairResult{PhoneID: p.PhoneID}
	again := false
	a.mu.Lock()
	code := a.pairCode
	switch {
	case len(code) != pairDigits || p.Code != code[:pairRoute] || !time.Now().Before(a.pairUntil) || proto.IDOf(p.PhonePub) != p.PhoneID:
		res.Reason = "invalid-code"
	case p.X == "":
		res.Reason = "old-app" // an app from before 2026-12-06 sends the code itself
	default:
		// The same claim again: a phone that lost its link to the server
		// sends it again on its next one, not knowing whether it got here,
		// and the answer to the first may still reach it (through the
		// server, on the new link). It gets the same answer, at no
		// attempt's cost: a new exchange in its place would leave the phone
		// confirming an answer that no longer counts. (The same message
		// is no new guess at the code: a server that sends it again learns
		// nothing it did not pass on the first time.)
		if w, ok := a.pairWait[p.PhoneID]; ok && w.x == p.X && time.Now().Before(w.until) {
			again = true
			res.OK, res.Y, res.Mac = true, w.y, w.mac
		} else if a.pairTries++; a.pairTries > pairMaxTries {
			a.pairCode, res.Reason = "", "too-many-attempts"
		}
	}
	a.mu.Unlock()
	if again {
		res.HostName = a.St.Cfg.Name
		// Anyone who passes the phone's messages on can send this as often
		// as they like: a line a minute for a phone (see refused).
		id := logSafe(p.PhoneID, 64)
		a.refused("pair-again:"+id, "pairing: phone %s sent its claim again: answered as before (no attempt used)", id)
		return res
	}
	if res.Reason != "" {
		return res
	}
	x, err := base64.StdEncoding.DecodeString(p.X)
	if err != nil {
		res.Reason = "bad-message"
		return res
	}
	side, msg, err := pake.NewPC(code)
	if err != nil {
		res.Reason = "internal"
		return res
	}
	pub := proto.PubB64(&a.St.Key.PublicKey)
	keys, err := side.Finish(x, proto.PairContext(p.PhoneID, proto.IDOf(pub), p.PhonePub, pub))
	if err != nil {
		res.Reason = "bad-message"
		return res
	}
	res.OK, res.HostName = true, a.St.Cfg.Name
	res.Y, res.Mac = base64.StdEncoding.EncodeToString(msg), base64.StdEncoding.EncodeToString(keys.PCConfirm)
	a.mu.Lock()
	if a.pairWait == nil {
		a.pairWait = map[string]pairPending{}
	}
	// The name is whatever the phone (or the server passing it on) says: it
	// is kept as a line of the log takes it, for the log is where it goes
	// (when the phone is paired, and when it is forgotten).
	a.pairWait[p.PhoneID] = pairPending{phone: Phone{ID: p.PhoneID, Pub: p.PhonePub, Name: logSafe(p.PhoneName, 64), Added: time.Now()}, want: keys.PhoneConfirm, until: time.Now().Add(time.Minute), x: p.X, y: res.Y, mac: res.Mac}
	a.mu.Unlock()
	return res
}

// pairConfirm takes a phone's confirmation: with the right one the phone is
// trusted from now on and the code is used up. What it returns tells the
// phone, which keeps this PC only then.
func (a *Agent) pairConfirm(p proto.PairConfirmReq) proto.PairResult {
	mac, _ := base64.StdEncoding.DecodeString(p.Mac)
	a.mu.Lock()
	pend, ok := a.pairWait[p.PhoneID]
	delete(a.pairWait, p.PhoneID)
	tries := a.pairTries
	ok = ok && time.Now().Before(pend.until) && pake.Check(mac, pend.want)
	if ok {
		a.pairCode, a.pairWait = "", nil
	}
	a.mu.Unlock()
	if !ok {
		a.Log.Printf("pairing: phone %s did not prove that it knows the code (attempt %d of %d)", logSafe(p.PhoneID, 64), tries, pairMaxTries)
		return proto.PairResult{PhoneID: p.PhoneID, Reason: "pair-rejected"}
	}
	if err := a.St.Trust(pend.phone); err != nil {
		a.Log.Printf("pairing: saving phone: %v", err)
		return proto.PairResult{PhoneID: p.PhoneID, Reason: "internal"}
	}
	a.Log.Printf("pairing: phone %s (%s) ok=true", pend.phone.ID, logSafe(pend.phone.Name, 64))
	return proto.PairResult{PhoneID: p.PhoneID, OK: true, HostName: a.St.Cfg.Name}
}

// handle takes a message from the server, all of it at once (serve leaves
// what is about a session to its worker, see handleWith).
func (a *Agent) handle(m proto.Msg) {
	a.handleWith(m, nil, func(job func()) { job() })
}

// handleWith takes a message from the server, which came on a connection
// that gone says the end of (nil: none to watch). What it says about a
// session (a request for one, once checkConnect has let it through, a
// signal, a bye) is left to later, which carries it out in the order given;
// the rest is done at once.
func (a *Agent) handleWith(m proto.Msg, gone <-chan struct{}, later func(func())) {
	switch m.T {
	case proto.TPairRequest:
		var p proto.PairRequest
		if m.Decode(&p) != nil {
			return
		}
		res := a.pairBegin(p)
		_ = a.send(proto.New(proto.TPairResult, res))
		if !res.OK {
			name := logSafe(p.PhoneName, 64)
			if proto.IDOf(p.PhonePub) != p.PhoneID {
				name = "?" // not the phone it says it is: whose name would that be
			}
			a.Log.Printf("pairing: phone %s (%s) refused: %s", logSafe(p.PhoneID, 64), name, res.Reason)
		}

	case proto.TPairConfirm:
		var p proto.PairConfirmReq
		if m.Decode(&p) != nil {
			return
		}
		_ = a.send(proto.New(proto.TPairResult, a.pairConfirm(p)))

	case proto.TConnect:
		var r proto.ConnectReq
		if m.Decode(&r) != nil || !validSid(m.Sid) {
			return
		}
		// Whether it is the phone's request at all (protocol 9: signed, see
		// connauth.go), before anything about a session changes.
		pub, opts, signed, no := a.checkConnect(m.Sid, r, time.Now())
		if no != nil {
			_ = a.send(proto.Msg{T: proto.TReject, Sid: m.Sid, Err: no.code})
			// Anyone who can reach the server can have this said, in any
			// phone's name: a line a minute for a phone (see refused), and
			// those in the name of phones not paired have lines of their
			// own, so that they leave room for the paired ones'.
			id := logSafe(r.PhoneID, 64)
			if no.code == "not-paired" {
				a.refusedStranger("connect:"+id, "session: rejected unpaired phone %s", id)
			} else {
				a.refused("connect:"+id, "session: refused phone %s's request through the server: %s", id, no.why)
			}
			return
		}
		later(func() { a.serverSession(m.Sid, r, pub, opts, signed, gone) })

	case proto.TSignal, proto.TBye:
		later(func() { a.serverSignal(m) })

	case proto.TUnpair:
		var u proto.UnpairReq
		if m.Decode(&u) != nil {
			return
		}
		// Signed for this PC as its key makes it, not as the server names it
		// (a server could name it another PC the phone once unpaired from).
		pub, ok := a.St.PhonePub(u.PhoneID, u.PhonePub)
		if !ok || !proto.Verify(pub, proto.UnpairPayload(a.hostID(), u.PhoneID), u.Sig) {
			id := logSafe(u.PhoneID, 64)
			if !ok {
				a.refusedStranger("unpair:"+id, "unpair: ignored a request for %s: no phone paired with this PC has that id and key", id)
			} else {
				a.refused("unpair:"+id, "unpair: ignored a request for %s with a bad signature", id)
			}
			return
		}
		if _, err := a.St.Forget(u.PhoneID); err != nil {
			a.Log.Printf("unpair: %v", err)
			return
		}
		a.Log.Printf("unpair: phone %s forgot this PC", logSafe(u.PhoneID, 64))
		// Its session, looked for once the phone is forgotten: one that
		// starts meanwhile (its request waiting for its turn, see serve, or
		// one on the local network) finds the phone forgotten (see
		// startSession).
		a.mu.Lock()
		s := a.sess
		a.mu.Unlock()
		if s != nil && s.phoneID == u.PhoneID {
			// Off the server connection's loop, as a bye (see serverBye).
			go s.CloseWith("unpaired", 0)
		}

	case proto.TPairOpen:
		a.pairAnswered("") // the server took the code

	case proto.TError:
		if m.Err == "code-taken" || m.Err == "bad-code" { // the answers to a pair-open
			a.pairAnswered(m.Err)
			return
		}
		a.Log.Printf("server error: %s", logSafe(m.Err, 100))
	}
}

// serverSession starts the session that a request through the server
// asked for (checkConnect let it through, and with it pub, opts and
// signed), unless the connection the request came on (gone: closed when it
// ends) ended as the request waited for its turn (see serve): the server
// has told the phone that this PC is gone, and the phone asks again.
func (a *Agent) serverSession(sid string, r proto.ConnectReq, pub *ecdsa.PublicKey, opts ConnectOpts, signed bool, gone <-chan struct{}) {
	select {
	case <-gone:
		id := logSafe(r.PhoneID, 64)
		a.refused("late:"+id, "session %s: phone %s's request dropped: the connection to the server it came on ended before its turn", sid, id)
		return
	default:
	}
	a.mu.Lock()
	ice := a.ice
	a.mu.Unlock()
	if len(r.ICE) > 0 {
		ice = r.ICE
	}
	// The name is the server's to say: it goes into the log, and that is all.
	s := a.startSession(sid, r.PhoneID, logSafe(r.PhoneName, 64), pub, opts, ice, a.send, "server")
	if signed {
		// From now on nothing unsigned in its name, once this session
		// is connected (not before: see there).
		go a.markSignsWhenConnected(s, r.PhoneID)
	}
}

// serverSignal takes a signal or a bye that came through the server, for
// the session it names when that is the agent's, through the server.
func (a *Agent) serverSignal(m proto.Msg) {
	a.mu.Lock()
	s := a.sess
	a.mu.Unlock()
	// A session on the local network is none of the server's business.
	if s == nil || s.sid != m.Sid || s.via != "server" {
		return
	}
	if m.T == proto.TBye {
		a.serverBye(s, m)
		return
	}
	s.OnSignal(m)
}

// What startSession makes a session with, and sets it going with:
// newSession and Session.Run, but in tests of the agent, which have no
// display, network or codec file for one.
var (
	makeSession = newSession
	runSession  = (*Session).Run
)

// startSession starts a phone's session, replacing any other, with the
// phone's signaling going through out (the server, or the phone's direct
// link on the local network). One at a time (startMu): so the session
// before has ended (CloseWith has run to its end) when the new one is
// made, and at most one session runs, the one in a.sess. That end is
// waited for also when it began before (a CloseWith in progress, as after
// the phone's "end"): its encoder and its connection closing, a fraction
// of a second, but not its display going idle or the desktop icons going
// back, which go on by themselves (see releaseDisplay): the phone gives up
// on a request it has no accept for after 8 s.
func (a *Agent) startSession(sid, phoneID, phoneName string, pub *ecdsa.PublicKey, opts ConnectOpts, ice []proto.ICEServer, out func(proto.Msg) error, via string) *Session {
	a.startMu.Lock()
	defer a.startMu.Unlock()
	a.mu.Lock()
	old := a.sess
	a.mu.Unlock()
	if old != nil {
		old.CloseWith("replaced", displayGrace)
	}
	s := makeSession(a, sid, phoneID, phoneName, pub, opts, ice, out, via)
	a.mu.Lock()
	a.sess = s
	a.mu.Unlock()
	// Unpaired as the request waited (for its turn, or for the session
	// before to end): the unpairing looked for the phone's session before
	// this one was the agent's, and found none to end. Looked at once it
	// is the agent's, as the unpairing looks for it once the phone is
	// forgotten: one of the two sees the other.
	if !a.St.Paired(phoneID) {
		s.CloseWith("unpaired", 0)
		return s
	}
	_ = out(proto.Msg{T: proto.TAccept, Sid: sid})
	// The name is whatever the phone (or the server passing it on) says.
	a.Log.Printf("session %s: phone %s (%s) connecting via %s, screen %dx%d scale %d, app v%d", sid, logSafe(phoneID, 64), logSafe(phoneName, 64), via, opts.W, opts.H, opts.Scale, opts.V)
	go runSession(s)
	return s
}

// CloseSession ends the current session, if any, and puts the display back
// at once: the session's, and one no session that runs uses (see
// dropUnusedLocked). It returns once the display is idle and the desktop
// icons are back as well (or closeWaitMax on), which both go on by
// themselves (see idleSoonLocked and restoreSoon): the host exits right
// after "host stopped". When the display cannot be turned off (the PC is
// locked, say), it returns once that was tried, and the icons wait for the
// display to be idle (see offDeskLocked): should the host stop now, they go
// back at its next start, from the file that keeps them (see desktopFile
// and Run).
func (a *Agent) CloseSession(reason string) {
	a.mu.Lock()
	s := a.sess
	a.mu.Unlock()
	if s != nil {
		s.CloseWith(reason, 0)
	}
	a.releaseUnused()
	// The icons' putting back begins as the display is idle (idleDisplay):
	// waited for once that is done.
	until := time.Now().Add(closeWaitMax)
	a.idling.wait(time.Until(until))
	a.restoring.wait(time.Until(until))
}

// closeWaitMax is longer than the display's going idle (a display change:
// seconds) and restoreDesktop's first try after it (its pause, and
// Explorer's time for the icons: deskWait in internal/win) take together,
// and shorter than palmdesk-host disconnect waits for its answer.
const closeWaitMax = 25 * time.Second

func (a *Agent) clearSession(s *Session) {
	a.mu.Lock()
	if a.sess == s {
		a.sess = nil
	}
	a.mu.Unlock()
}

// current reports whether s is the agent's session.
func (a *Agent) current(s *Session) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.sess == s
}

// errSessionClosed is acquireDisplay's answer to a session that has ended.
var errSessionClosed = errors.New("the session has ended")

// acquireDisplay gives session s a w×h display at the given scale, for the
// refresh rate hz (rateFor). A display kept from the previous session is
// reused as it is when the size matches. A session that has ended gets
// errSessionClosed, and the display is left as it is: whatever it took now
// nobody would give back (CloseWith has run), and the display may be kept
// for a phone meanwhile, or be another session's.
func (a *Agent) acquireDisplay(s *Session, w, h, scale, hz int, modes [][2]int) (win.Monitor, int, int, *win.Placements, error) {
	a.dmu.Lock()
	defer a.dmu.Unlock()
	if s.closed() {
		return win.Monitor{}, 0, 0, nil, errSessionClosed
	}
	l := a.lease
	if l != nil && l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	if l != nil && l.w == w && l.h == h && rateServes(l.asked, l.hz, hz) {
		if m, ok := win.MonitorOf(l.mon.Device); ok && int(m.Rect.W()) == w && int(m.Rect.H()) == h {
			l.mon, l.inUse, l.owner = m, true, s
			if scale > 0 && scale != l.scale {
				was := l.scale
				if applied, err := win.SetScale(m.Device, scale); err == nil {
					l.scale = applied
				}
				if m2, ok := win.MonitorOf(m.Device); ok {
					l.mon = m2
				}
				if l.scale != was {
					a.refitDesktop()
				}
			}
			return l.mon, l.scale, l.hz, l.places, nil
		}
	}
	// The display changes: an encoder kept on it is no use.
	if sb := a.standby; sb != nil {
		a.standby = nil
		go sb.stop()
	}
	if l == nil && a.desk == nil {
		// The phone is about to take the whole desktop when there is no other
		// monitor: remember the icons. Under dmu, so that whether a.desk has
		// them is settled at once (see restoreDesktop): Explorer is waited
		// for deskSnapWait at most (see win.SnapshotDesktop), so one that
		// hangs holds the display up that long, not for good. When Windows
		// does not say whether there are other monitors, the icons are left
		// alone.
		if others, err := win.OtherDisplays(); err != nil {
			a.Log.Printf("desktop icons: not recorded: %v", err)
		} else if !others {
			if d, err := win.SnapshotDesktop(); err != nil {
				a.Log.Printf("desktop icons: %v", err)
			} else {
				a.desk = d
				if a.deskFile != "" {
					_ = d.Save(a.deskFile)
				}
			}
		}
	}
	a.fitGen.Add(1) // an arranging of the icons for the display as it was stops
	mon, applied, rate, err := a.VD.Activate(w, h, scale, hz, modes...)
	if err != nil {
		// Nobody else would settle what is left (the session ends, with no
		// display to give back): a display kept for a phone, its timer
		// stopped above, is let go of; without one, the display goes back
		// to its idle policy (Activate marked it as it found it), and icons
		// recorded go back. One in use is left to the session using it,
		// which gives it back as it ends (a session changing its size: see
		// reconfigure; one that ended while it was set up: see setupDisplay).
		if l == nil || !l.inUse {
			a.idleSoonLocked(a.dropKeptLocked()) // (nil without one)
		}
		return win.Monitor{}, 0, 0, nil, err
	}
	if l == nil {
		l = &lease{places: win.NewPlacements()}
		a.lease = l
	}
	l.w, l.h, l.scale, l.hz, l.asked, l.mon, l.inUse, l.owner = w, h, applied, rate, hz, mon, true, s
	a.refitDesktop()
	return mon, applied, rate, l.places, nil
}

// releaseDisplay ends session s's use of the display; it reports whether the
// display is kept, for grace (an encoder may keep the picture ready on it,
// see startStandby). After grace (or at once) the windows go back where they
// were and the display goes idle, on a goroutine of its own (see
// idleSoonLocked): a session that waits for s's end to start (see
// startSession) does not wait for a display change too. A display s does
// not use is left alone: given back already, or another session's now (one
// that took it over as s ended while it was being set up for s).
func (a *Agent) releaseDisplay(s *Session, grace time.Duration) bool {
	a.dmu.Lock()
	defer a.dmu.Unlock()
	kept, idle := a.releaseLocked(s, grace)
	if idle != nil {
		a.idleSoonLocked(idle)
	}
	return kept
}

// releaseLocked is releaseDisplay with dmu held, but for the display's going
// idle: it returns the lease to idle now (nil: none).
func (a *Agent) releaseLocked(s *Session, grace time.Duration) (bool, *lease) {
	l := a.lease
	if l == nil || !l.inUse || l.owner != s {
		return false, nil
	}
	l.inUse, l.owner = false, nil
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	if grace > 0 {
		l.timer = time.AfterFunc(grace, func() { a.expireLease(l) })
		return true, nil
	}
	a.lease = nil
	return false, l
}

// releaseUnused gives back at once the display no session that runs uses,
// if there is one (see dropUnusedLocked). One that a session which runs
// uses is left to that session.
func (a *Agent) releaseUnused() {
	a.dmu.Lock()
	defer a.dmu.Unlock()
	if l := a.dropUnusedLocked(); l != nil {
		a.idleSoonLocked(l)
	}
}

// dropUnusedLocked lets go of the display no session that runs uses, with
// dmu held, and returns it (nil: none) for idleDisplay: one kept after a
// phone left (see dropKeptLocked), or one that a session which has ended
// still holds. That session ended while the display was being set up for
// it, with none to give back as it ended, and gives it back once it is set
// up (see setupDisplay), with the grace it ended with: kept for half an
// hour after "phone left". The PC's ending of the session waits for none
// of that: the display goes now, and the session then finds none of its own
// to give back (see releaseLocked).
func (a *Agent) dropUnusedLocked() *lease {
	if l := a.lease; l != nil && l.inUse && l.owner != nil && l.owner.closed() {
		l.inUse, l.owner = false, nil
	}
	return a.dropKeptLocked()
}

// dropKeptLocked lets go of the display kept for no session, if there is
// one, with dmu held, and returns it (nil: none) for idleDisplay.
func (a *Agent) dropKeptLocked() *lease {
	l := a.lease
	if l == nil || l.inUse {
		return nil
	}
	if l.timer != nil {
		l.timer.Stop()
		l.timer = nil
	}
	a.lease = nil
	return l
}

// noteScale records a scale the phone changed during a session, and has
// the desktop icons arranged for it.
func (a *Agent) noteScale(scale int) {
	a.dmu.Lock()
	if l := a.lease; l != nil && l.scale != scale {
		l.scale = scale
		a.refitDesktop()
	}
	a.dmu.Unlock()
}

func (a *Agent) expireLease(l *lease) {
	a.dmu.Lock()
	defer a.dmu.Unlock()
	if a.lease != l || l.inUse {
		return
	}
	a.lease = nil
	a.idleSoonLocked(l)
}

// idleSoonLocked has idleDisplay put the display of lease l back to idle
// (l nil: none was kept, no windows were moved) on a goroutine of its own,
// which CloseSession waits for. Call it with dmu held, as the display is
// let go of: until it is off, the desktop icons do not go back (goingIdle),
// and CloseSession, which lets go of the display under dmu too, finds it
// on its way.
func (a *Agent) idleSoonLocked(l *lease) {
	a.goingIdle++
	a.idling.add()
	go func() {
		defer a.idling.done()
		a.idleDisplay(l)
	}()
}

// idleDisplay puts the windows of lease l back where they were (l nil: none
// were moved), the display back to its idle policy, and then has the
// desktop icons put back (see restoreSoon), or has them wait for the
// display to be idle (see offDeskLocked). Run it through idleSoonLocked.
// The display is turned off under dmu, and only while no session has taken
// it meanwhile: a session that began right after (a phone connecting as the
// kept display ran out, the phone that ended its session connecting again
// at once, or a second phone) has it set up under dmu, and had it turned
// off right after that.
func (a *Agent) idleDisplay(l *lease) {
	a.dropStandby(nil)
	if l != nil {
		l.places.RestoreAll()
	}
	a.dmu.Lock()
	a.goingIdle--
	taken := a.lease != nil
	var err error
	var d *win.DesktopLayout
	if !taken {
		err = a.VD.Deactivate() // dmu, then the display's own lock: as in acquireDisplay
		d = a.offDeskLocked(err)
	}
	waits := a.deskAfterIdle
	a.dmu.Unlock()
	switch {
	case taken:
		return // the icons stay as they are, for the new session
	case err != nil:
		a.Log.Printf("display off: %v", err)
		if waits {
			a.Log.Printf("desktop icons: put back once the display is idle")
		}
	default:
		a.Log.Printf("display: back to idle")
	}
	if d != nil {
		// Not waited for: it takes a second at the least, and as long as
		// Explorer takes. Should a session take the display before the
		// icons are back, the putting back gives way to it, or its
		// arranging of them comes after (see putDesktopBack). The host's
		// stopping waits for it (CloseSession).
		a.restoreSoon(d)
	}
}

// offDeskLocked is idleDisplay's look at the desktop icons recorded for a
// phone (desk) once the display was turned off, err being what came of it
// (Deactivate), with dmu held: it returns the layout to put back now (nil:
// none). After an error the display may still be as the phone had it
// (Windows did not say which monitors there are, as while the PC is
// locked, and nothing was changed; or a mode did not go back): the icons
// would go back onto the phone's screen, and the layout, let go of after
// that, would be lost. They wait instead (deskAfterIdle) until the idle
// policy takes, which the host tries every few seconds (IdleDisplay).
func (a *Agent) offDeskLocked(err error) *win.DesktopLayout {
	a.deskAfterIdle = err != nil && a.desk != nil
	if err != nil {
		return nil
	}
	return a.desk
}

// IdleDisplay applies the display's idle policy (win.VirtualDisplay.Idle),
// as the host does every few seconds while no session runs, and then puts
// back the desktop icons that waited for it (see offDeskLocked). It returns
// what Idle returned.
func (a *Agent) IdleDisplay() error {
	a.dmu.Lock()
	// dmu, then the display's own lock, as in acquireDisplay: what Idle
	// says is still so as the icons are looked at.
	err := a.VD.Idle()
	d := a.idleDeskLocked(err)
	a.dmu.Unlock()
	if d != nil {
		a.restoreSoon(d)
	}
	return err
}

// idleDeskLocked is IdleDisplay's look at the desktop icons once the idle
// policy was applied, err being what came of it, with dmu held: it returns
// the layout to put back now (nil: none). Only icons that wait for the
// display to be idle (deskAfterIdle) go back here, and only once it is:
// Idle took, and no phone's display is about (none kept, none being let go
// of, whose own idleDisplay settles the icons). Idle does nothing while a
// phone has the display (and says nothing went wrong).
func (a *Agent) idleDeskLocked(err error) *win.DesktopLayout {
	if err != nil || !a.deskAfterIdle || a.lease != nil || a.goingIdle > 0 {
		return nil
	}
	a.deskAfterIdle = false
	return a.desk
}

// restoreSoon has restoreDesktop put the desktop icons back on a goroutine
// of its own, which CloseSession waits for (its first try: the tries after
// a failure go on in the background as they did).
func (a *Agent) restoreSoon(d *win.DesktopLayout) {
	a.restoring.add()
	go func() {
		defer a.restoring.done()
		a.restoreDesktop(d)
	}()
}

// pending counts work on its way, for whoever waits until there is none.
// (A sync.WaitGroup may not be added to while it is waited for, and any
// session's end may begin the display's going idle, or a restore of the
// icons, at any time.)
type pending struct {
	mu   sync.Mutex
	n    int
	none chan struct{} // closed once n is back to 0
}

func (p *pending) add() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n == 0 {
		p.none = make(chan struct{})
	}
	p.n++
}

func (p *pending) done() {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.n--; p.n == 0 {
		close(p.none)
	}
}

// wait waits until none is on its way, for limit at most; it reports
// whether that came.
func (p *pending) wait(limit time.Duration) bool {
	p.mu.Lock()
	n, none := p.n, p.none
	p.mu.Unlock()
	if n == 0 {
		return true
	}
	t := time.NewTimer(limit)
	defer t.Stop()
	select {
	case <-none:
		return true
	case <-t.C:
		return false
	}
}

// Status is reported by the local control API.
type Status struct {
	Connected bool    `json:"connected"`
	ID        string  `json:"id"`
	Server    string  `json:"server"`
	Interface string  `json:"interface"`
	Phones    []Phone `json:"phones"`
	// PhonesError: phones.json is damaged, and why (the phones paired are
	// not known then: no list, rather than an empty one).
	PhonesError string `json:"phonesError,omitempty"`
	Session     string `json:"session,omitempty"`
	// Watching: the session's phone is connected with the app in front (a
	// session may also wait for an app that is in the background).
	Watching bool `json:"watching,omitempty"`
	// Video: what the session has sent so far.
	Video    *VideoStats `json:"video,omitempty"`
	Display  string      `json:"display,omitempty"`
	PairCode string      `json:"pairCode,omitempty"`
	// Router: whether a connection from outside reached this PC's own
	// address the last time a phone tried (reach.go).
	Router string `json:"router,omitempty"`
}

func (a *Agent) Status() Status {
	a.mu.Lock()
	st := Status{Connected: a.connected, ID: a.id, Server: a.St.Cfg.Server, Interface: a.iface.Name}
	st.Phones, st.PhonesError = statusPhones(a.St)
	if a.sess != nil {
		st.Session = a.sess.sid
		st.Watching = a.sess.watching()
		v := a.sess.videoStats()
		st.Video = &v
	}
	if a.pairCode != "" && time.Now().Before(a.pairUntil) {
		st.PairCode = a.pairCode
	}
	a.mu.Unlock()
	if r, ok := LastReach(); ok {
		st.Router = r.Summary()
	}
	a.dmu.Lock()
	if l := a.lease; l != nil {
		state := "in use"
		if !l.inUse {
			state = "kept for reconnect"
		}
		st.Display = fmt.Sprintf("%s %dx%d at %d%% (%s)", l.mon.Device, l.w, l.h, l.scale, state)
	}
	a.dmu.Unlock()
	return st
}

// statusPhones is what the status says of the paired phones: the list, or,
// while phones.json is damaged, none and why (an empty list would say that
// no phone is paired; see servePhones).
func statusPhones(st *Store) ([]Phone, string) {
	if err := st.PhonesDamaged(); err != nil {
		return nil, err.Error()
	}
	return st.Phones(), ""
}

// ServeControl runs the loopback-only control API used by the CLI. Requests
// must name this exact address (so a web page cannot reach it through DNS
// rebinding) and carry the token only administrators can read.
func (a *Agent) ServeControl(ctx context.Context) error {
	mux := http.NewServeMux()
	guard := func(post bool, h http.HandlerFunc) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			if r.Host != ControlAddr {
				http.Error(w, "forbidden", http.StatusForbidden)
				return
			}
			if a.Token == "" || subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+a.Token)) != 1 {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			if post && r.Method != http.MethodPost {
				http.Error(w, "POST only", http.StatusMethodNotAllowed)
				return
			}
			h(w, r)
		}
	}
	mux.HandleFunc("/status", guard(false, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(a.Status())
	}))
	mux.HandleFunc("/pair", guard(true, a.servePair))
	mux.HandleFunc("/disconnect", guard(true, func(w http.ResponseWriter, r *http.Request) {
		a.CloseSession("ended on PC")
		_, _ = w.Write([]byte("ok\n"))
	}))
	mux.HandleFunc("/reach", guard(true, func(w http.ResponseWriter, r *http.Request) {
		out, err := a.Reach()
		if err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		_, _ = w.Write(append([]byte(out), '\n'))
	}))
	mux.HandleFunc("/test-loss", guard(true, func(w http.ResponseWriter, r *http.Request) {
		// For tests: throws away a share of the session's video packets.
		share, _ := strconv.ParseFloat(r.URL.Query().Get("drop"), 64)
		secs, _ := strconv.Atoi(r.URL.Query().Get("for"))
		a.mu.Lock()
		s := a.sess
		a.mu.Unlock()
		if s == nil || share < 0 || share > 0.9 || secs <= 0 || secs > 600 {
			http.Error(w, "no session, or drop not 0-0.9, or for not 1-600 seconds", http.StatusConflict)
			return
		}
		s.TestLoss(share, r.URL.Query().Get("twice"), time.Duration(secs)*time.Second)
		_, _ = w.Write([]byte("ok" + string(rune(10))))
	}))
	mux.HandleFunc("/phones", guard(false, a.servePhones))
	mux.HandleFunc("/forget", guard(true, func(w http.ResponseWriter, r *http.Request) {
		gone, err := a.St.Forget(r.URL.Query().Get("id"))
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadRequest)
			return
		}
		a.mu.Lock()
		s := a.sess
		a.mu.Unlock()
		for _, p := range gone {
			// Phones paired before 2026-12-07 kept their names as they came (see pairBegin).
			a.Log.Printf("forgot phone %s (%s)", logSafe(p.ID, 64), logSafe(p.Name, 64))
			if s != nil && s.phoneID == p.ID {
				s.CloseWith("unpaired on PC", 0)
			}
		}
		_ = json.NewEncoder(w).Encode(gone)
	}))
	ln, err := net.Listen("tcp", ControlAddr)
	if err != nil {
		return err
	}
	srv := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	go func() { <-ctx.Done(); _ = srv.Close() }()
	return srv.Serve(ln)
}

// servePair is the control API's /pair: it opens a pairing code (see
// openPairing) and says what came of it. When none could be opened (the
// server did not take one, phones.json is damaged) "error" says why.
func (a *Agent) servePair(w http.ResponseWriter, r *http.Request) {
	code, until, warning, err := a.openPairing(a.sendPairOpen)
	resp := map[string]any{}
	if len(code) == pairDigits {
		resp["code"], resp["until"] = code, until
		resp["spaced"] = code[:3] + " " + code[3:6] + " " + code[6:] // easier to read off and type
	}
	if warning != "" {
		resp["warning"] = warning
	}
	if err != nil {
		resp["error"] = err.Error()
	}
	_ = json.NewEncoder(w).Encode(resp)
}

// servePhones is the control API's /phones: the paired phones. While
// phones.json is damaged that list is not known, and an empty one would say
// that no phone is paired: the answer is an error that says why.
func (a *Agent) servePhones(w http.ResponseWriter, r *http.Request) {
	if err := a.St.PhonesDamaged(); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = json.NewEncoder(w).Encode(a.St.Phones())
}
