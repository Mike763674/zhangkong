//go:build windows

package host

import (
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"

	"palmdesk/internal/win"
)

// These tests stay off the PC's display: the agent has no virtual display
// (a.VD is nil, so a call that would change the display panics instead), and
// what they call decides before anything there is looked at.

func testSession(a *Agent) *Session {
	return &Session{a: a, done: make(chan struct{})}
}

// A display set up for a refresh rate serves a phone that asks for it again
// where the PC gave less (setting it up again gives no more, and costs a
// mode change and the picture kept ready: a phone on the local network asks
// for 120 each time it connects), and one that asks for what it runs at.
func TestRateServes(t *testing.T) {
	for _, c := range []struct {
		asked, got, want int
		serves           bool
	}{
		{60, 60, 60, true},
		{120, 120, 120, true},
		{120, 60, 120, true}, // the PC gives no more than 60
		{120, 60, 60, true},  // it runs at 60
		{90, 90, 90, true},
		{120, 59, 60, true}, // a display at 59 Hz is a 60 Hz one
		{60, 60, 120, false},
		{60, 60, 90, false},
		{90, 60, 120, false}, // set up for 90: 120 is tried
		{120, 120, 60, false},
		{120, 120, 90, false},
	} {
		if got := rateServes(c.asked, c.got, c.want); got != c.serves {
			t.Errorf("set up for %d Hz, at %d Hz, asked for %d: %v, want %v", c.asked, c.got, c.want, got, c.serves)
		}
	}
}

// A session gives back only the display it uses: not one given back
// already, nor one another session took over meanwhile (a session that
// ended while its display was being set up gave back its successor's).
func TestReleaseOnlyOwnDisplay(t *testing.T) {
	a := &Agent{}
	s1, s2 := testSession(a), testSession(a)
	l := &lease{inUse: true, owner: s2}
	a.lease = l
	if kept, idle := a.releaseLocked(s1, displayGrace); kept || idle != nil || !l.inUse || l.owner != s2 || l.timer != nil {
		t.Fatal("a session gave back the display another one uses")
	}

	kept, idle := a.releaseLocked(s2, time.Hour)
	timer := l.timer
	if timer != nil {
		t.Cleanup(func() { timer.Stop() })
	}
	if !kept || idle != nil || a.lease != l || l.inUse || l.owner != nil || timer == nil {
		t.Fatalf("given back for an hour: kept %v, idle %v, in use %v, timer %v", kept, idle != nil, l.inUse, timer != nil)
	}
	// Once more (the session's end, and its display set up as it ended):
	// nothing, not even at once.
	if kept, idle := a.releaseLocked(s2, 0); kept || idle != nil || a.lease != l || l.timer != timer {
		t.Fatal("a display given back already was given back again")
	}

	timer.Stop()
	l.timer = nil
	l.inUse, l.owner = true, s1
	if kept, idle := a.releaseLocked(s1, 0); kept || idle != l || a.lease != nil || l.inUse || l.timer != nil {
		t.Fatal("a display given back at once was not let go of")
	}
}

// After a display change that failed (see acquireDisplay), a display kept
// after a phone left goes at once. One that a session uses stays with that
// session, which gives it back itself: also when the session has ended (as
// the display was being set up for it).
func TestDropKept(t *testing.T) {
	a := &Agent{}
	if a.dropKeptLocked() != nil {
		t.Fatal("no display, and one was let go of")
	}
	l := &lease{inUse: true, owner: testSession(a)}
	a.lease = l
	if a.dropKeptLocked() != nil || a.lease != l {
		t.Fatal("a display in use was let go of")
	}
	ended := testSession(a)
	close(ended.done)
	l.owner = ended
	if a.dropKeptLocked() != nil || a.lease != l || !l.inUse || l.owner != ended {
		t.Fatal("a display a session that has ended uses was let go of")
	}
	l.inUse, l.owner = false, nil
	timer := time.AfterFunc(time.Hour, func() {})
	t.Cleanup(func() { timer.Stop() })
	l.timer = timer
	if a.dropKeptLocked() != l || a.lease != nil || l.timer != nil {
		t.Fatal("the display kept for a phone was not let go of")
	}
	if timer.Stop() {
		t.Error("its timer was left running")
	}
}

// Ended on the PC (see CloseSession): the display goes at once, also one
// that a session which has ended still holds (it ended while the display
// was being set up for it, and would keep it for the grace it ended with:
// half an hour after "phone left"). One that a session which runs uses
// stays with it: say one that began just after the PC's ending looked for
// the session to end.
func TestDropUnused(t *testing.T) {
	a := &Agent{Log: log.New(io.Discard, "", 0)}
	running := testSession(a)
	l := &lease{inUse: true, owner: running}
	a.lease = l
	if a.dropUnusedLocked() != nil || a.lease != l || !l.inUse || l.owner != running {
		t.Fatal("the display a session that runs uses was let go of")
	}
	a.CloseSession("test") // no session of the agent's: only the display is looked at
	if a.lease != l || !l.inUse || l.owner != running {
		t.Fatal("ending on the PC took the display a session that runs uses")
	}

	ended := testSession(a)
	close(ended.done)
	l.owner = ended
	if a.dropUnusedLocked() != l || a.lease != nil || l.inUse || l.owner != nil || l.timer != nil {
		t.Fatal("the display a session that has ended holds was not let go of")
	}
	// That session, its display set up, finds none of its own to give back:
	// none is kept for half an hour.
	if kept, idle := a.releaseLocked(ended, displayGrace); kept || idle != nil || a.lease != nil {
		t.Fatal("the display let go of was given back again")
	}

	timer := time.AfterFunc(time.Hour, func() {})
	t.Cleanup(func() { timer.Stop() })
	k := &lease{timer: timer}
	a.lease = k
	if a.dropUnusedLocked() != k || a.lease != nil || k.timer != nil {
		t.Fatal("the display kept for a phone was not let go of")
	}
	if timer.Stop() {
		t.Error("its timer was left running")
	}
}

// A session that has ended takes no display (it would not give it back),
// and the display kept for a phone is left as it is, its timer running.
func TestAcquireDisplayEnded(t *testing.T) {
	a := &Agent{Log: log.New(io.Discard, "", 0)}
	s := testSession(a)
	close(s.done)
	timer := time.AfterFunc(time.Hour, func() {})
	t.Cleanup(func() { timer.Stop() })
	l := &lease{w: 1000, h: 2000, hz: 60, asked: 60, timer: timer}
	a.lease = l
	// Another size than the kept one: past the check, nothing but Activate
	// would come, on no virtual display.
	_, _, _, _, err := a.acquireDisplay(s, 1100, 2000, 200, 60, nil)
	if err != errSessionClosed {
		t.Fatalf("err %v, want errSessionClosed", err)
	}
	if a.lease != l || l.inUse || l.owner != nil || l.timer != timer || !timer.Stop() {
		t.Fatal("the display kept for a phone was touched")
	}
}

// A display given back at once goes idle on a goroutine of its own:
// releaseDisplay returns before it is off, so a session that waits for the
// one before to end (see startSession) does not wait for a display change
// too. Until it is off, or found taken, the desktop icons do not go back;
// and it is not turned off when a session took it meanwhile (it was set up
// for that one a moment ago).
func TestReleaseDisplayGoesIdleOnItsOwn(t *testing.T) {
	var logged syncBuffer
	a := &Agent{Log: log.New(&logged, "", 0)}
	s, next := testSession(a), testSession(a)
	a.lease = &lease{inUse: true, owner: s, places: win.NewPlacements()}
	d := &win.DesktopLayout{}
	a.desk = d
	// The display's going idle first stops the standby encoder (see
	// dropStandby): with this one held, it waits there until the test lets
	// it go on. (Marked as taken by a session: stopping it then stops no
	// encoder, and it has none.)
	sb := &standby{timer: time.AfterFunc(time.Hour, func() {}), taken: true}
	a.standby = sb
	sb.mu.Lock()
	// goOn lets it go on, with the display taken by the next session
	// meanwhile: it finds it so, and does not turn it off (which it would
	// do on no virtual display).
	taken := &lease{inUse: true, owner: next}
	goOn := func() {
		a.dmu.Lock()
		a.lease = taken
		a.dmu.Unlock()
		sb.mu.Unlock()
	}
	released := make(chan bool, 1)
	go func() { released <- a.releaseDisplay(s, 0) }()
	select {
	case kept := <-released:
		if kept {
			t.Error("given back at once, and kept")
		}
	case <-time.After(5 * time.Second):
		goOn()
		select {
		case <-released:
		case <-time.After(10 * time.Second):
		}
		t.Fatal("giving the display back waited for it to go idle")
	}
	a.dmu.Lock()
	_, put := a.restoreTurnLocked(d, 0)
	going := a.goingIdle
	a.dmu.Unlock()
	if put || going != 1 {
		t.Errorf("the icons went back as the display was being let go of (%v), %d displays going idle", put, going)
	}
	goOn()
	if !a.idling.wait(10 * time.Second) {
		t.Fatal("the display's going idle did not end")
	}
	a.dmu.Lock()
	defer a.dmu.Unlock()
	if a.lease != taken || a.goingIdle != 0 || a.standby != nil || a.desk != d || a.deskAfterIdle || logged.String() != "" {
		t.Fatalf("lease %v, going idle %d, standby left %v, icons kept %v, waiting %v, log %q", a.lease == taken, a.goingIdle, a.standby != nil, a.desk == d, a.deskAfterIdle, logged.String())
	}
}

// The desktop icons go back once the display is idle, not before. When
// turning it off failed (Windows did not say which monitors there are, as
// while the PC is locked), it may still be as the phone had it: the icons
// put back there would be put onto the phone's screen, and the layout let
// go of after that, lost. They wait until the idle policy takes (the host
// tries every few seconds: IdleDisplay), with no phone's display about.
func TestIconsWaitForIdleDisplay(t *testing.T) {
	a := &Agent{}
	d := &win.DesktopLayout{}
	locked := errors.New("the monitors are left as they are")
	a.dmu.Lock()
	defer a.dmu.Unlock()
	a.desk = d
	if a.offDeskLocked(locked) != nil || !a.deskAfterIdle {
		t.Fatal("the icons went back onto a display that was not turned off, or do not wait")
	}
	if _, ok := a.restoreTurnLocked(d, 0); ok {
		t.Error("a putting back on its way went ahead while they wait")
	}
	if a.idleDeskLocked(locked) != nil || !a.deskAfterIdle {
		t.Fatal("the icons went back while the idle policy still did not take")
	}
	// A phone takes the display meanwhile (Idle then does nothing, and says
	// nothing went wrong), or one has just let go of it.
	a.lease = &lease{inUse: true}
	if a.idleDeskLocked(nil) != nil || !a.deskAfterIdle {
		t.Fatal("the icons went back under a phone's display")
	}
	a.lease = nil
	a.goingIdle = 1
	if a.idleDeskLocked(nil) != nil || !a.deskAfterIdle {
		t.Fatal("the icons went back as a phone's display was being let go of")
	}
	a.goingIdle = 0
	if a.idleDeskLocked(nil) != d || a.deskAfterIdle {
		t.Fatal("the icons did not go back once the display was idle")
	}
	if _, ok := a.restoreTurnLocked(d, 0); !ok {
		t.Error("the putting back did not go ahead")
	}
	// Idle is applied every few seconds: the icons go back once.
	if a.idleDeskLocked(nil) != nil {
		t.Fatal("the icons went back again")
	}
	// Turned off as it should be: they go back at once, as always.
	if a.offDeskLocked(nil) != d || a.deskAfterIdle {
		t.Fatal("the icons did not go back with the display turned off")
	}
	// No icons recorded (there are other monitors): nothing waits.
	a.desk = nil
	if a.offDeskLocked(locked) != nil || a.deskAfterIdle {
		t.Fatal("nothing recorded, and something waits")
	}
}

// A putting back of the icons that a session overtook (it took the display,
// and gave it back, while Explorer was still at it) keeps the layout: that
// session's arranging of the icons for its phone may still come after it on
// Explorer's thread, which carries it out without looking again, and the
// putting back that follows the session puts them back after that. Only the
// last putting back lets go of the layout, and the file that keeps it.
func TestRestoreOvertakenKeepsLayout(t *testing.T) {
	file := filepath.Join(t.TempDir(), "desktop.json")
	a := &Agent{deskFile: file}
	d := &win.DesktopLayout{Mode: 1, Size: 48}
	if err := d.Save(file); err != nil {
		t.Fatal(err)
	}
	a.desk = d
	kept := func() bool {
		_, err := os.Stat(file)
		return a.desk == d && err == nil
	}
	a.dmu.Lock()
	defer a.dmu.Unlock()
	first, ok := a.restoreTurnLocked(d, 0)
	if !ok {
		t.Fatal("the icons did not go back with the display idle")
	}
	// While Explorer puts them back, a session takes the display (its
	// arranging of the icons comes after this one's, see acquireDisplay and
	// refitDesktop), and gives it back at once.
	a.fitGen.Add(1)
	a.lease = &lease{inUse: true}
	if _, ok := a.restoreTurnLocked(d, 0); ok {
		t.Error("the icons went back under a phone's display")
	}
	a.lease = nil
	a.goingIdle++ // let go of: its going idle on its way (see idleSoonLocked)
	if _, ok := a.restoreTurnLocked(d, 0); ok {
		t.Error("the icons went back before the display was off")
	}
	a.goingIdle-- // off: its putting back begins
	if a.restoreDoneLocked(d, first) || !kept() {
		t.Fatal("the putting back that the session overtook let go of the layout")
	}
	second, ok := a.restoreTurnLocked(d, 0)
	if !ok {
		t.Fatal("the putting back after the session did not go ahead")
	}
	// Two at once (the first still at it): only the last lets go.
	third, ok := a.restoreTurnLocked(d, 0)
	if !ok || a.restoreDoneLocked(d, second) || !kept() {
		t.Fatal("a putting back let go of the layout with a newer one on its way")
	}
	if !a.restoreDoneLocked(d, third) || a.desk != nil {
		t.Fatal("the last putting back kept the layout")
	}
	if _, err := os.Stat(file); !os.IsNotExist(err) {
		t.Fatalf("the layout's file is still there: %v", err)
	}
	// Back already: nothing more goes back, and nothing is let go of again.
	if _, ok := a.restoreTurnLocked(d, 0); ok || a.restoreDoneLocked(d, third) {
		t.Fatal("a layout let go of went back again")
	}

	// A retry of a putting back gives way to a newer one (restoreGen).
	a.desk = d
	gen := a.restoreGen.Add(1)
	if _, ok := a.restoreTurnLocked(d, gen); !ok {
		t.Fatal("the current retry did not go ahead")
	}
	a.restoreGen.Add(1)
	if _, ok := a.restoreTurnLocked(d, gen); ok {
		t.Fatal("an older retry went ahead")
	}
}

// What the display does for a phone (kept on, the nudge window) is turned
// on or off for the session that runs only: not for one that has ended (Run
// starting late, a display change that finished after the end), nor one that
// is not the agent's.
func TestScreenOnlyForTheSession(t *testing.T) {
	a := &Agent{}
	s, other := testSession(a), testSession(a)
	ran := 0
	set := func() { ran++ }
	s.screen(set)
	if ran != 0 {
		t.Fatal("set for a session that is not the agent's")
	}
	a.sess = s
	s.screen(set)
	if ran != 1 {
		t.Fatal("not set for the agent's session")
	}
	other.screen(set)
	if ran != 1 {
		t.Fatal("set for another session")
	}
	close(s.done)
	s.screen(set)
	if ran != 1 {
		t.Fatal("set for a session that has ended")
	}
}
