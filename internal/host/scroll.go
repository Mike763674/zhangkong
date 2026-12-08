//go:build windows

package host

import (
	"fmt"
	"math"
	"sync"
	"time"

	"palmdesk/internal/win"
)

// wheelScroller turns two-finger scrolling on the phone into mouse-wheel
// input on the PC, or a touch drag for web pages. Finger movement is paced
// out evenly here (so Wi-Fi hiccups don't make the page jump), and a flick
// keeps gliding at the PC's own pace, slowing down like a phone list does.
// Every app takes the wheel, unlike touch.
//
// How movement becomes input depends on what is under the pointer
// (win.ScrollTargetAt), so that what is on screen moves with the fingers:
//
//   - a web page (Chromium's page area: Chrome, Edge, apps built on them):
//     one touch contact, put down where the pointer is and dragged 1:1 with
//     the fingers, lifted when they lift; the browser glides on by itself,
//     as on a touchscreen laptop. Measured in Chrome and Edge, the page
//     follows from the first frame, where the wheel takes ~200 ms to catch
//     up (the browser animates every wheel step); a mouse wheel's whole
//     notches are smooth too but go in 100 px lumps. The contact only goes
//     down once the fingers have moved past the browser's touch slop, so a
//     page never takes it for a tap or a long press; a shorter scroll goes
//     out as wheel;
//   - an ordinary window: fine steps, 120 per 100 px at 100% scaling (a web
//     page's notch);
//   - a terminal showing its history: fine steps by its rows (Windows
//     Terminal scrolls a few rows per notch and keeps the fractions);
//   - a full-screen program in a terminal (Claude Code, vim, less), which
//     takes the wheel itself: fine steps for every pixel the fingers move,
//     more of them when the fingers are fast (appGain), with no glide. This
//     is how the reference app sends it (a commercial remote-desktop
//     program whose scrolling in terminals is smooth), as recorded with
//     tools/testing/wheelwatch: a wheel amount every 5 ms that follows the
//     fingers, a few units when they go slowly and about 200 at a time in
//     a flick, nothing after they lift. Windows
//     Terminal passes a notch on to the program each time 120 units have
//     come, so the program hears notches as often as the fingers are fast,
//     without a break; Claude Code scrolls 3 rows for a notch 80 ms or more
//     after the last and speeds up by itself for notches that come sooner
//     (see ccWheel), which is what makes a quick swipe run on smoothly.
//     (Until 2026-12-06 whole notches went out here, timed so that the rows
//     scrolled were exactly the rows the fingers had covered: a slow scroll
//     moved 3 rows four times a second and a quick one in runs of three
//     notches with a tenth of a second between them. It kept to the
//     fingers and looked jerky next to the reference app.)
type wheelScroller struct {
	mu             sync.Mutex
	opMu           sync.Mutex // held while contact operations go out, taken before mu is released
	pendX, pendY   float64    // finger movement (desktop pixels) not scrolled yet
	velX, velY     float64    // glide speed, desktop pixels per second
	gliding        bool
	carryX, carryY float64 // wheel units short of a whole step
	scale          func() int
	kick           chan struct{}
	done           <-chan struct{}
	logf           func(string, ...any)

	target    win.ScrollTarget
	looking   bool // finding out what is under the pointer
	lookSince time.Time
	gen       int
	appAcc    int32     // wheel units a full-screen terminal program has not had as a notch yet
	appAt     time.Time // when it last had a notch
	appOwed   float64   // wheel units the fingers have earned that have not gone out yet
	appSpeed  float64   // how fast the fingers are going over it (pixels a second)
	cc        ccWheel   // what Claude Code makes of the notches it hears

	// video reports the pictures and bytes sent to the phone so far and how
	// far behind sending got since the last call (nil: not known): what a
	// scroll cost goes into its log line.
	video  func() (frames, bytes int64, behind time.Duration)
	lost   func() (packets, nacked int64) // packets sent so far, and how many the phone asked for again (nil: not known)
	lStart [2]int64
	vStart [2]int64
	moved  float64 // pixels the fingers moved this gesture

	// This gesture's wheel input, for the log and the self-test.
	active  bool
	lifted  bool
	gStart  time.Time
	units   [2]int64 // fine wheel units sent (vertical, horizontal)
	notches int      // notches a full-screen terminal program heard
	rows    float64  // rows scrolled (terminals; a full-screen program: by Claude Code's rule)
	steps   int

	// Where the phone has the pointer: a gesture begins there (nil: where
	// the pointer is). The session's, which a touch that carried the hidden
	// pointer along cannot have moved (see Session.pointerHome).
	home func() (x, y int32)
	// back puts the pointer back after a touch carried it along, at (x, y)
	// unless the phone has it elsewhere by then (see Session.putBack; nil:
	// at (x, y), 80 ms later).
	back func(x, y int32)

	// A web page scrolled by touch (target.Touch).
	touch    func() *win.Touch // the digitizer (nil: the wheel only)
	onPan    func(bool)        // a touch drag carries the hidden pointer: its reports wait
	lookAt   [2]int32          // the pointer when the gesture began: the contact goes down there
	tRect    win.RECT          // the screen the digitizer covers
	tDown    bool              // the contact is down
	tAt      [2]float64        // where it is (desktop pixels)
	tHeld    [2]float64        // movement before it went down (see touchSlop)
	tRelease [2]float64        // the fingers' speed when they lifted (pixels per second)
	tMoved   float64           // how far it was dragged this gesture
	tGrips   int               // times it went down this gesture (again at a screen edge)
	tCoast   int               // ticks it moves on at the fingers' speed before it lifts
	tMovedAt time.Time         // when it last moved
	tFling   time.Time         // the last lift at speed: the page may still be gliding
}

// touchOp is one thing to do with the contact once the lock is released.
type touchOp struct {
	a    string // "d", "m", "u", "c"; "on"/"off": tell onPan; "back": the pointer back
	x, y float64
}

const (
	// touchMinMove is how far the fingers move before the contact goes
	// down, enough to know which way they go. The contact then moves on
	// at once by Chromium's touch slop (15 DIP: measured, a 100 px drag
	// at 175% scrolls 73.5 px), which Chromium takes off the first scroll:
	// the page starts scrolling without a jump and never sees a tap or a
	// long press.
	touchMinMove = 6.0
	touchSlop    = 15.0 // Chromium's, in DIP
	touchEdge    = 3.0  // pixels kept from the screen's edges
	// touchRest is how long the contact rests before lifting when the
	// fingers had stopped: the page then sees no speed to glide on (its
	// velocity tracker looks back 100 ms).
	touchRest = 110 * time.Millisecond
	// flingFor is how long after a fast lift a page may still be gliding:
	// touching the phone then stops it, as touching a list does.
	flingFor = 2500 * time.Millisecond
)

const (
	wheelTick = 4 * time.Millisecond
	smoothTau = 0.0157 // seconds: finger movement goes out 40% per 8 ms
	glideTau  = 0.35   // seconds for a glide to slow to a third
	glideMax  = 8000.0 // desktop pixels per second
	glideMin  = 150.0  // slower releases just stop

	appSpeedTau = 0.012 // seconds the fingers' speed over a full-screen terminal program is evened out over
	// appNotchEvery is the least time between two notches such a program
	// hears: a picture's time at 60 a second, so every notch can be seen.
	// It also keeps Claude Code's count steady: it takes a notch under 5 ms
	// after the last for 1 row and one after 5 ms or more for many (it
	// speeds up by 6 or 7 rows a notch). The reference app's amounts come 5 ms apart, so
	// which of the two a notch gets is chance there; here it is always the
	// second, and the same swipe always goes as far.
	appNotchEvery = 16 * time.Millisecond
	lookFor       = 150 * time.Millisecond // longest wait to learn what is under the pointer
)

// How many wheel units a full-screen terminal program gets (see appGain and
// appStepLocked). Variables, so that the fit against the reference app's recording in
// scroll_test.go can try other values.
var (
	appFast     = 2800.0 // pixels a second: faster fingers get more units a pixel...
	appMost     = 1.3    // ...up to this many times
	appMostOwed = 1440.0 // units that wait to go out at most (12 notches, 0.2 s)
)

// ccWheel follows how Claude Code (2.1.x, Windows) turns wheel notches into
// rows, for the log: 3 rows after a pause, 1 for a notch under 5 ms behind
// the last, and a fast ramp for notches 5-80 ms apart.
type ccWheel struct {
	at         time.Time
	mult, frac float64
	dir        int
}

// rows is what a notch in direction dir (+1 up, -1 down) at t scrolls; it
// moves the state on, like the real thing.
func (c *ccWheel) rows(dir int, t time.Time) float64 {
	f := float64(t.Sub(c.at)) / float64(time.Millisecond)
	same := dir == c.dir
	c.at, c.dir = t, dir
	if same && f < 5 {
		return 1
	}
	if !same || f > 500 {
		c.mult, c.frac = 3, 0
	} else {
		ne := math.Pow(0.5, f/150)
		top := 36.0
		if f >= 80 {
			top = 3
		}
		c.mult = math.Min(top, 1+(c.mult-1)*ne+7*ne)
	}
	x := c.mult + c.frac
	r := math.Floor(x)
	c.frac = x - r
	return r
}

// newWheelScroller starts a scroller. touch gives the digitizer for web
// pages (nil: always the wheel); onPan hears when a touch drag starts and
// ends (it carries the hidden pointer along).
func newWheelScroller(done <-chan struct{}, scale func() int, logf func(string, ...any), touch func() *win.Touch, onPan func(bool)) *wheelScroller {
	w := &wheelScroller{scale: scale, kick: make(chan struct{}, 1), done: done, logf: logf, touch: touch, onPan: onPan}
	go w.loop()
	return w
}

func (w *wheelScroller) poke() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// event applies one message: "b" a scroll begins (fingers down: a glide
// stops, as when touching a moving list), "m" the fingers moved by dx, dy
// desktop pixels, "e" they lifted at dx, dy pixels per second, "x" stop.
func (w *wheelScroller) event(a string, dx, dy float64) {
	var hx, hy int32
	if a == "b" {
		hx, hy = w.where()
	}
	var ops []touchOp
	w.mu.Lock()
	switch a {
	case "b":
		ops = w.beginLocked(hx, hy)
		go w.look(w.gen, hx, hy)
	case "m":
		w.pendX += dx
		w.pendY += dy
		w.moved += math.Hypot(dx, dy)
	case "e":
		v := math.Hypot(dx, dy)
		if v > glideMax {
			dx, dy, v = dx*glideMax/v, dy*glideMax/v, glideMax
		}
		if v >= glideMin {
			w.velX, w.velY, w.gliding = dx, dy, true
		}
		w.tRelease = [2]float64{dx, dy}
		w.tCoast = 2
		w.lifted = true
	case "x":
		w.gliding, w.velX, w.velY = false, 0, 0
		w.pendX, w.pendY, w.appOwed = 0, 0, 0
		w.tHeld = [2]float64{}
		w.lifted = true
		ops = w.liftLocked(true)
		if !w.tFling.IsZero() && time.Since(w.tFling) < flingFor {
			// The page may still be gliding from the last lift: a touch
			// stops it, called off at once so it is never a tap.
			w.tFling = time.Time{}
			x, y := float64(w.lookAt[0]), float64(w.lookAt[1])
			ops = append(ops, touchOp{a: "d", x: x, y: y}, touchOp{a: "c", x: x, y: y})
		}
	}
	w.opMu.Lock() // before the state lock goes: contact operations go out in the order they were decided
	w.mu.Unlock()
	w.applyTouch(ops)
	w.opMu.Unlock()
	w.poke()
}

// where is where a gesture begins: where the phone has the pointer.
func (w *wheelScroller) where() (int32, int32) {
	if w.home != nil {
		return w.home()
	}
	_, _, x, y := win.Cursor()
	return x, y
}

// beginLocked starts a gesture at (x, y), where the phone has the pointer;
// a contact an unfinished gesture left down is called off (no glide). Until
// look says what is under the pointer (or for good, when it has not said
// within lookFor) the gesture goes as the plain wheel, which scrolls what
// is under the pointer whatever it is, and not as the last gesture went: a
// web page's touch would go down where that one's pointer was.
func (w *wheelScroller) beginLocked(x, y int32) []touchOp {
	ops := w.liftLocked(true)
	w.logGestureLocked()
	w.gliding, w.velX, w.velY = false, 0, 0
	w.pendX, w.pendY, w.carryX, w.carryY, w.appAcc, w.appSpeed, w.appOwed = 0, 0, 0, 0, 0, 0, 0
	w.gen++
	w.looking, w.lookSince = true, time.Now()
	w.target, w.lookAt, w.tRect = win.ScrollTarget{}, [2]int32{x, y}, win.RECT{}
	w.active, w.lifted, w.gStart = true, false, time.Now()
	w.units, w.notches, w.rows, w.steps = [2]int64{}, 0, 0, 0
	w.moved = 0
	if w.video != nil {
		f, b, _ := w.video()
		w.vStart = [2]int64{f, b}
	}
	if w.lost != nil {
		p, n := w.lost()
		w.lStart = [2]int64{p, n}
	}
	w.tHeld, w.tRelease, w.tMoved, w.tGrips = [2]float64{}, [2]float64{}, 0, 0
	return ops
}

// liftLocked takes the contact off the page, if it is down: "u" lets the
// page glide on at the fingers' speed, cancel (or a contact that was only
// waiting) does not.
func (w *wheelScroller) liftLocked(cancel bool) []touchOp {
	if !w.tDown {
		return nil
	}
	w.tDown = false
	a := "c" // fingers that stopped before lifting: the page stops too
	if !cancel && math.Hypot(w.tRelease[0], w.tRelease[1]) >= glideMin {
		a = "u" // the page glides on at the speed the contact had
		w.tFling = time.Now()
	}
	return []touchOp{{a: a, x: w.tAt[0], y: w.tAt[1]}, {a: "off"}, {a: "back", x: float64(w.lookAt[0]), y: float64(w.lookAt[1])}}
}

// applyTouch carries out contact operations, outside the lock.
func (w *wheelScroller) applyTouch(ops []touchOp) {
	if len(ops) == 0 {
		return
	}
	var t *win.Touch
	if w.touch != nil {
		t = w.touch()
	}
	for _, op := range ops {
		switch op.a {
		case "on", "off":
			if w.onPan != nil {
				w.onPan(op.a == "on")
			}
		case "back":
			// The touch carried the hidden pointer along: put it back where
			// the phone has it, once the lift is through.
			x, y := int32(op.x), int32(op.y)
			if w.back != nil {
				w.back(x, y)
				continue
			}
			time.AfterFunc(80*time.Millisecond, func() { _ = win.MouseMove(x, y) })
		default:
			if t == nil {
				continue
			}
			if err := t.EventAt(op.a, panContact, int32(math.Round(op.x)), int32(math.Round(op.y))); err != nil && w.logf != nil {
				w.logf("scroll: touch %s: %v", op.a, err)
			}
		}
	}
}

// look finds out what the wheel will scroll at (x, y), for the gesture gen.
func (w *wheelScroller) look(gen int, x, y int32) {
	t := win.ScrollTargetAt(x, y)
	var r win.RECT
	if t.Touch {
		// A page goes by touch only with a digitizer on the screen the
		// pointer is on.
		t.Touch = false
		if w.touch != nil {
			if dev := w.touch(); dev != nil {
				r = dev.Rect()
				t.Touch = x >= r.Left && x < r.Right && y >= r.Top && y < r.Bottom
			}
		}
	}
	w.found(gen, t, r)
}

// found takes what look found for gesture gen: t, on the digitizer's
// screen r (for a web page). In time, or later while the fingers are still
// on the phone and no contact is down: until then the gesture went as the
// plain wheel, and changing over has nothing to undo. (Finding out takes a
// few milliseconds, but for the COM work it may wait behind: an app list
// being made, a program being opened.)
func (w *wheelScroller) found(gen int, t win.ScrollTarget, r win.RECT) {
	w.mu.Lock()
	if w.gen == gen && !w.tDown && (w.looking || !w.lifted) {
		w.target, w.looking, w.tRect = t, false, r
	}
	w.mu.Unlock()
	w.poke()
}

func (w *wheelScroller) logGestureLocked() {
	if !w.active {
		return
	}
	w.active = false
	if w.logf == nil || w.steps == 0 {
		return
	}
	d := time.Since(w.gStart).Round(10 * time.Millisecond)
	t := w.target
	cost := ""
	if w.video != nil {
		f, b, behind := w.video()
		cost = fmt.Sprintf("; %d pictures, %d KB sent, sending at most %d ms behind", f-w.vStart[0], (b-w.vStart[1])>>10, behind.Milliseconds())
		if w.lost != nil {
			if p, n := w.lost(); n > w.lStart[1] {
				cost += fmt.Sprintf(", %d of %d packets asked for again", n-w.lStart[1], p-w.lStart[0])
			}
		}
	}
	switch {
	case t.Touch && w.tGrips > 0:
		w.logf("scroll: page in %s by touch: dragged %.0f px, let go at %.0f px/s (%d grip(s)) in %v%s", t.Exe, w.tMoved, math.Hypot(w.tRelease[0], w.tRelease[1]), w.tGrips, d, cost)
	case t.Touch:
		w.logf("scroll: page in %s, too short for touch: %d units down, %d across in %v", t.Exe, w.units[0], w.units[1], d)
	case t.Terminal && t.App:
		w.logf("scroll: full-screen program in %s: fingers %.0f px, %d units, heard as %d notches, about %.0f rows in %v%s", t.Class, w.moved, w.units[0], w.notches, w.rows, d, cost)
	case t.Terminal && t.RowH > 0:
		w.logf("scroll: terminal history in %s: %d units, %.0f rows (row %dpx, %d per notch) in %v%s", t.Class, w.units[0], w.rows, t.RowH, t.Lines, d, cost)
	default:
		w.logf("scroll: window %s: %d units down, %d across in %v%s", t.Class, w.units[0], w.units[1], d, cost)
	}
}

func (w *wheelScroller) loop() {
	t := time.NewTicker(wheelTick)
	defer t.Stop()
	idle := true
	last := time.Now()
	for {
		if idle {
			select {
			case <-w.done:
				return
			case <-w.kick:
				last = time.Now().Add(-wheelTick)
			}
		} else {
			select {
			case <-w.done:
				return
			case <-t.C:
			case <-w.kick:
				continue
			}
		}
		scale := w.scale()
		now := time.Now()
		dt := math.Min(now.Sub(last).Seconds(), 0.05)
		last = now
		w.mu.Lock()
		ops, wheelY, wheelX, rest := w.tickLocked(now, dt, scale)
		idle = rest
		w.opMu.Lock()
		w.mu.Unlock()
		w.applyTouch(ops)
		w.opMu.Unlock()
		if wheelY != 0 || wheelX != 0 {
			_ = win.MouseWheel(wheelY, wheelX)
		}
	}
}

// tickLocked is one step of the scroller, dt seconds after the last: what
// the fingers moved meanwhile becomes contact operations or wheel units to
// send. idle: nothing is left to do until the next event.
func (w *wheelScroller) tickLocked(now time.Time, dt float64, scale int) (ops []touchOp, wheelY, wheelX int32, idle bool) {
	if w.looking && now.Sub(w.lookSince) < lookFor {
		// Wait to know what is under the pointer; the movement keeps.
		return nil, 0, 0, false
	}
	w.looking = false // not known by then: the plain wheel, unless found says while the fingers are down
	tg := w.target
	if tg.Touch || (tg.Terminal && tg.App) {
		// A page glides on by itself; a full-screen terminal program
		// stops with the fingers (Claude Code runs on by itself for
		// notches that come fast: see appGain).
		w.gliding = false
	}
	// Finger movement goes out over a few ticks: smooth, ~15 ms behind.
	k := 1 - math.Exp(-dt/smoothTau)
	ex, ey := w.pendX*k, w.pendY*k
	if tg.Touch && w.lifted {
		// The fingers are off: the rest goes out at the speed they had,
		// which the page measures to glide on at.
		ex, ey = w.pendX, w.pendY
		v, p := math.Hypot(w.tRelease[0], w.tRelease[1]), math.Hypot(w.pendX, w.pendY)
		if v >= glideMin && p > v*dt {
			ex, ey = w.pendX*v*dt/p, w.pendY*v*dt/p
		}
	}
	if math.Abs(w.pendX) < 1 {
		ex = w.pendX
	}
	if math.Abs(w.pendY) < 1 {
		ey = w.pendY
	}
	w.pendX -= ex
	w.pendY -= ey
	if w.gliding {
		ex += w.velX * dt
		ey += w.velY * dt
		k := math.Exp(-dt / glideTau)
		w.velX *= k
		w.velY *= k
		if math.Hypot(w.velX, w.velY) < 25 {
			w.gliding = false
		}
	}
	settled := !w.gliding && w.pendX == 0 && w.pendY == 0
	switch {
	case tg.Touch:
		ops, wheelY, wheelX = w.touchStepLocked(ex, ey, dt, settled, scale)
	case tg.Terminal && tg.App:
		// Fingers down: the text comes down (wheel up).
		wheelY = w.appStepLocked(ey, dt, now)
	case tg.Terminal && tg.RowH > 0:
		// Windows Terminal scrolls Lines rows per notch, fractions kept.
		uy := ey*120/(float64(max(tg.Lines, 1))*float64(tg.RowH)) + w.carryY
		iy := math.Trunc(uy)
		w.carryY = uy - iy
		wheelY = int32(iy)
		w.rows += ey / float64(tg.RowH)
	default:
		// 120 wheel units (one notch) scroll a web page 100 px at 100%
		// scaling: at this rate the page stays under the fingers.
		g := 1.2 / (math.Max(float64(scale), 100) / 100)
		uy := ey*g + w.carryY  // fingers down: the page comes down (wheel up)
		ux := -ex*g + w.carryX // fingers right: the page goes right (wheel left)
		iy, ix := math.Trunc(uy), math.Trunc(ux)
		w.carryY, w.carryX = uy-iy, ux-ix
		wheelY, wheelX = int32(iy), int32(ix)
	}
	if wheelY != 0 || wheelX != 0 {
		w.units[0] += int64(wheelY)
		w.units[1] += int64(wheelX)
		w.steps++
	}
	idle = settled && !(w.tDown && w.lifted) && math.Abs(w.appOwed) < 1
	if idle && w.lifted {
		w.logGestureLocked()
	}
	return ops, wheelY, wheelX, idle
}

// appStepLocked turns finger movement of ey pixels (in dt seconds) into
// wheel units for a full-screen terminal program, by the reference app's rule (see
// appGain), and follows what the program hears of them: Windows Terminal
// passes on a notch when 120 units have come one way (and starts over from
// nothing), and Claude Code makes rows of it (for the log). Notches go out
// no closer together than appNotchEvery: what the fingers have earned
// beyond that waits (appOwed) and goes out after it, a notch a picture, so
// a short quick flick still gets all its notches.
func (w *wheelScroller) appStepLocked(ey, dt float64, now time.Time) int32 {
	// How fast the fingers are going, evened out over a few steps.
	if dt > 0 {
		w.appSpeed += (math.Abs(ey)/dt - w.appSpeed) * (1 - math.Exp(-dt/appSpeedTau))
	}
	w.appOwed += ey * appGain(w.target.RowH, w.appSpeed)
	w.appOwed = math.Max(-appMostOwed, math.Min(appMostOwed, w.appOwed))
	owed := int32(w.appOwed) // whole units, towards zero
	if owed == 0 {
		return 0
	}
	dir := int32(1)
	if owed < 0 {
		dir = -1
	}
	if (w.appAcc > 0 && dir < 0) || (w.appAcc < 0 && dir > 0) {
		w.appAcc = 0 // the other way: the terminal starts over
	}
	room := 120 - dir*w.appAcc // units to the next notch
	u := owed
	notch := dir*owed >= room
	if notch {
		if now.Sub(w.appAt) < appNotchEvery {
			// Too soon for a notch: up to one unit short of it.
			u, notch = dir*(room-1), false
		} else {
			u = dir * room
		}
	}
	w.appOwed -= float64(u)
	if notch {
		w.appAcc, w.appAt = 0, now
		w.notches++
		w.rows += float64(dir) * w.cc.rows(int(dir), now)
	} else {
		w.appAcc += u
	}
	return u
}

// appGain is how many wheel units a full-screen terminal program gets for a
// pixel of finger movement at the given speed (pixels a second). Slow
// fingers: a notch for every three rows they cover, which is the three rows
// such a program scrolls for a notch (at 33 px rows 1.2 units a pixel; the reference app
// sends 1). Faster than appFast it grows with the speed, up to appMost
// times. The reference app doubles its amounts for fingers faster than about 2800 px/s and
// doubles them again above 5600, but a notch is all that the program hears
// of an amount, however large: what counts is the notches, and with these
// values the user's 38 recorded fast swipes come to as many notches here as
// with the reference app and scroll as far by Claude Code's rule (median 104 rows both;
// TestAppWheelFit tries other values).
func appGain(rowH int32, speed float64) float64 {
	g := 1.2
	if rowH > 0 {
		g = 40 / float64(rowH)
	}
	return g * math.Max(1, math.Min(appMost, speed/appFast))
}

// touchStepLocked moves the page's contact by (ex, ey): it goes down where
// the pointer once the fingers have moved touchMinMove, grips again when
// it runs into the screen's edge, and lifts when the fingers have lifted
// and all their movement is out. A scroll too short for touch goes out as
// wheel units.
func (w *wheelScroller) touchStepLocked(ex, ey, dt float64, settled bool, scale int) (ops []touchOp, wheelY, wheelX int32) {
	slop := touchSlop * math.Max(float64(scale), 100) / 100
	if !w.tDown {
		w.tHeld[0] += ex
		w.tHeld[1] += ey
		held := math.Hypot(w.tHeld[0], w.tHeld[1])
		if held < touchMinMove || (w.lifted && w.tGrips > 0) {
			if w.lifted && settled && w.tHeld != [2]float64{} {
				// Too short for touch (or left after the lift): wheel units.
				g := 1.2 / (math.Max(float64(scale), 100) / 100)
				wheelY, wheelX = int32(math.Round(w.tHeld[1]*g)), int32(math.Round(-w.tHeld[0]*g))
				w.units[0] += int64(wheelY)
				w.units[1] += int64(wheelX)
				w.steps++
				w.tHeld = [2]float64{}
			}
			return
		}
		// Down where the pointer is, then on by the browser's slop the way
		// the fingers go; what they moved meanwhile follows smoothly.
		x0, y0 := float64(w.lookAt[0]), float64(w.lookAt[1])
		ux, uy := w.tHeld[0]/held, w.tHeld[1]/held
		w.tDown = true
		w.tGrips++
		ops = append(ops, touchOp{a: "on"})
		ops = append(ops, w.gripLocked(x0, y0, ux, uy, slop)...)
		w.pendX += w.tHeld[0]
		w.pendY += w.tHeld[1]
		w.tHeld = [2]float64{}
		return
	}
	ops = append(ops, w.moveLocked(ex, ey, slop)...)
	if w.lifted && settled {
		gliding := math.Hypot(w.tRelease[0], w.tRelease[1]) >= glideMin
		if gliding && w.tCoast > 0 {
			// Coast on at the fingers' speed for a frame before lifting:
			// the page has no still frame before its own glide picks up.
			w.tCoast--
			return append(ops, w.moveLocked(w.tRelease[0]*dt, w.tRelease[1]*dt, slop)...), 0, 0
		}
		if !gliding && time.Since(w.tMovedAt) < touchRest {
			// Fingers that stopped: the contact rests first, reporting
			// where it is every tick. The page works out the speed to glide
			// on from the last reports, however old: still ones make it 0.
			return append(ops, touchOp{a: "m", x: w.tAt[0], y: w.tAt[1]}), 0, 0
		}
		ops = append(ops, w.liftLocked(false)...)
	}
	return
}

// moveLocked moves the contact by (ex, ey); at the screen's edge it lets
// go without a glide and grips again with room to go on.
func (w *wheelScroller) moveLocked(ex, ey, slop float64) (ops []touchOp) {
	if ex == 0 && ey == 0 {
		return nil
	}
	nx, ny := w.tAt[0]+ex, w.tAt[1]+ey
	if r, ok := w.touchRect(); ok && (nx < float64(r.Left)+touchEdge || nx > float64(r.Right-1)-touchEdge || ny < float64(r.Top)+touchEdge || ny > float64(r.Bottom-1)-touchEdge) {
		d := math.Hypot(ex, ey)
		gx, gy := w.regrip(ex, ey, r)
		ops = append(ops, touchOp{a: "c", x: w.tAt[0], y: w.tAt[1]})
		ops = append(ops, w.gripLocked(gx, gy, ex/d, ey/d, slop)...)
		w.tGrips++
		nx, ny = w.tAt[0]+ex, w.tAt[1]+ey
	}
	ops = append(ops, touchOp{a: "m", x: nx, y: ny})
	w.tMoved += math.Hypot(ex, ey)
	w.tAt = [2]float64{nx, ny}
	w.tMovedAt = time.Now()
	w.steps++
	return ops
}

// gripLocked puts the contact down at (x, y) and moves it on by the
// browser's touch slop in direction (ux, uy): the page starts scrolling
// without moving yet.
func (w *wheelScroller) gripLocked(x, y, ux, uy, slop float64) []touchOp {
	if r, ok := w.touchRect(); ok {
		// Keep the slop's end on the screen: start further back if need be.
		ex, ey := x+ux*slop, y+uy*slop
		lx, hx := float64(r.Left)+touchEdge, float64(r.Right-1)-touchEdge
		ly, hy := float64(r.Top)+touchEdge, float64(r.Bottom-1)-touchEdge
		x += math.Max(lx, math.Min(hx, ex)) - ex
		y += math.Max(ly, math.Min(hy, ey)) - ey
	}
	w.tAt = [2]float64{x + ux*slop, y + uy*slop}
	return []touchOp{{a: "d", x: x, y: y}, {a: "m", x: w.tAt[0], y: w.tAt[1]}}
}

// touchRect is the screen the contact is on.
func (w *wheelScroller) touchRect() (win.RECT, bool) {
	return w.tRect, w.tRect.W() > 0 && w.tRect.H() > 0
}

// regrip picks where the contact goes down again after running into the
// screen's edge while moving by (ex, ey): where the gesture began (the
// pointer, over what is being scrolled), moved back from that edge if it
// leaves less than a quarter of the screen to go.
func (w *wheelScroller) regrip(ex, ey float64, r win.RECT) (float64, float64) {
	x, y := float64(w.lookAt[0]), float64(w.lookAt[1])
	lo, hi := float64(r.Left)+touchEdge, float64(r.Right-1)-touchEdge
	room := float64(r.W()) / 4
	if ex > 0 {
		x = math.Min(x, hi-room)
	} else if ex < 0 {
		x = math.Max(x, lo+room)
	}
	x = math.Max(lo, math.Min(hi, x))
	lo, hi = float64(r.Top)+touchEdge, float64(r.Bottom-1)-touchEdge
	room = float64(r.H()) / 4
	if ey > 0 {
		y = math.Min(y, hi-room)
	} else if ey < 0 {
		y = math.Max(y, lo+room)
	}
	y = math.Max(lo, math.Min(hi, y))
	return x, y
}

// WheelSelfTest plays what a two-finger swipe up on the phone sends into
// the wheel scroller, which scrolls whatever is under the pointer: "fast",
// a 600 px drag over 0.3 s and a release at 2000 px/s; "slow", 400 px over
// 0.65 s, stopping before the fingers lift. Down instead of up with "down";
// "stop" is "fast" with a finger on the phone 0.25 s after the lift, which
// stops the glide.
func WheelSelfTest(kind string, scale int, logf func(string, ...any)) {
	done := make(chan struct{})
	defer close(done)
	var dev *win.Touch // web pages go by touch, as in a session
	var once sync.Once
	touch := func() *win.Touch {
		once.Do(func() {
			t, err := win.NewTouch()
			if err != nil {
				logf("touch: %v", err)
				return
			}
			for _, m := range win.Monitors() {
				if m.Primary {
					t.SetRect(m.Rect)
				}
			}
			dev = t
		})
		return dev
	}
	defer func() {
		if dev != nil {
			time.Sleep(100 * time.Millisecond) // the pointer goes back first
			dev.Close()
		}
	}()
	w := newWheelScroller(done, func() int { return scale }, logf, touch, nil)
	sign := -1.0 // fingers up: the text goes up
	if kind == "down" || kind == "slow-down" || kind == "flick-down" {
		sign = 1
	}
	n, step, gap, release := 20, 30.0, 15*time.Millisecond, 2000.0
	switch kind {
	case "slow", "slow-down":
		n, step, gap, release = 40, 10, 16*time.Millisecond, 0
	case "flick", "flick-down":
		// A flick as phones send it (seen on the phone: 350-520 px in
		// 50-80 ms, let go at 5000-8000 px/s): 8 moves 8 ms apart.
		n, step, gap, release = 8, 50, 8*time.Millisecond, 6250
	}
	_, _, px, py := win.Cursor()
	if win.ScrollTargetAt(px, py).Terminal {
		// How far the terminal moved. Only terminals: on a long web page
		// this asks the browser for all of its text and holds it up for
		// half a minute.
		top0 := win.TopRowAt(px, py)
		defer func() {
			time.Sleep(150 * time.Millisecond)
			logf("top row before %q, after %q", top0, win.TopRowAt(px, py))
		}()
	}
	w.event("b", 0, 0)
	for i := 0; i < n; i++ {
		w.event("m", 0, sign*step)
		time.Sleep(gap)
	}
	w.event("e", 0, sign*release)
	if kind == "stop" {
		time.Sleep(250 * time.Millisecond)
		w.event("x", 0, 0)
	}
	time.Sleep(50 * time.Millisecond)
	for {
		w.mu.Lock()
		idle := !w.active
		w.mu.Unlock()
		if idle {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
	w.mu.Lock()
	logf("target: %+v; finger travel %.0f px", w.target, float64(n)*step)
	w.mu.Unlock()
}
