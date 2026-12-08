//go:build windows

package host

import (
	"sync"
	"time"
)

// nudger keeps the phone from being one picture behind the screen.
//
// A picture reaches the encoder only when the screen is composed again
// (see win.Nudge), so each frame that comes out is followed by a nudge:
// the screen is composed once more and what it showed last comes out too.
// A nudge's own frame must not start the next round, or the screen would
// be composed for ever. A frame that follows a nudge closely is taken for
// that nudge's; after it come a few more nudges, further and further apart,
// then none: they bring out a change that happened to share its picture
// with a nudge (a frame that follows a nudge and carries real content
// restarts them, quickly). After a burst of changes the screen thus goes
// still within about a second, a few almost empty frames later.
//
// Measured (selftest latency, changes 350-650 ms apart): 35-47 ms from a
// change to its picture, the slowest 50-63 ms, where without nudges it was
// 60-120 ms with the slowest at 115-355 ms, depending on what else moved on
// screen. (Nudging ahead of a change, at every refresh, was tried for the
// moments after the phone's input: no faster.)
type nudger struct {
	mu    sync.Mutex
	nudge func()
	on    bool
	gen   int // invalidates timers
	phase int // nudges since the last frame that was not a nudge's
	last  time.Time
	floor int // the smallest frame seen: one in which nothing changed
	area  int // the screen's pixels (0: not known), see stillMax

	nudges   int   // in all
	own      int   // frames a nudge brought with nothing new in them
	ownBytes int64 // and their size: what the nudges cost

	lastFrame time.Time // the last frame that was not a nudge's
	steady    bool      // frames keep coming: the next one will do what the closer nudges are for
}

// When the nudges of a round go out, after the frame and after each other.
// A screen on which something changes several times a second (a spinner, a
// clock with seconds) gets the first one only: the next frame is never far,
// and three more pictures for each of its frames would cost more traffic
// than the frames themselves.
var (
	nudgeAfter       = [...]time.Duration{0, 20 * time.Millisecond, 50 * time.Millisecond, 150 * time.Millisecond, 400 * time.Millisecond}
	nudgeAfterSteady = [...]time.Duration{0, 150 * time.Millisecond, 400 * time.Millisecond}
)

const (
	nudgeWindow = 28 * time.Millisecond  // a frame this soon after a nudge is the nudge's
	nudgeGap    = 12 * time.Millisecond  // nudges at least this far apart
	nudgeBusy   = 200 * time.Millisecond // frames closer than this: the screen keeps changing
)

// stillMax is the most a frame can weigh in which nothing changed. The
// smallest frame seen so far says what such a frame looks like only once
// the screen has been still; until then (a session that starts on a busy
// screen) it is some frame with content, and frames a little bigger passed
// for empty: a five-second session logged 45 "frames with nothing new" of
// 11 KB each. A frame of skipped blocks goes with the size of the picture:
// measured 0.36-0.88 KB at 2.5 million pixels with H.265 and 0.1 KB with
// H.264, so the bound is set well above that.
func (n *nudger) stillMax() int {
	if n.area <= 0 {
		return 1 << 30
	}
	return n.area/1500 + 400
}

// setArea tells the nudger how many pixels the screen has.
func (n *nudger) setArea(pixels int) {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.area = pixels
	n.mu.Unlock()
}

// delays is the round's schedule.
func (n *nudger) delays() []time.Duration {
	if n.steady {
		return nudgeAfterSteady[:]
	}
	return nudgeAfter[:]
}

func newNudger(nudge func()) *nudger { return &nudger{nudge: nudge} }

// start begins a round as if a frame had just come out: for when the
// phone starts to watch (what it is shown first may be a picture behind).
func (n *nudger) start() {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	n.on = true
	n.phase = 0
	n.steady = false
	n.fireLocked(time.Now())
}

// pause stops nudging while nobody watches.
func (n *nudger) pause() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.on = false
	n.gen++
	n.mu.Unlock()
}

// reset forgets what an empty frame looks like (another encoder writes
// other sizes).
func (n *nudger) reset() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.floor = 0
	n.mu.Unlock()
}

// frame hears that a frame of size bytes came out of the encoder.
func (n *nudger) frame(size int, now time.Time) {
	if n == nil {
		return
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if !n.on {
		return
	}
	if n.floor == 0 || size < n.floor {
		n.floor = size
	}
	empty := size <= n.floor+n.floor/4+32 && size <= n.stillMax()
	if now.Sub(n.last) <= nudgeWindow {
		if empty {
			n.own++
			n.ownBytes += int64(size)
		}
		// The nudge's own frame. If it carries real content, more may be
		// waiting behind it (the screen is moving): the next nudge soon.
		if !empty && n.phase > 1 {
			n.phase = 1
			n.armLocked(n.delays()[1])
		}
		return
	}
	n.steady = now.Sub(n.lastFrame) < nudgeBusy
	n.lastFrame = now
	n.phase = 0
	n.fireLocked(now)
}

// stats is how many nudges went out, and how many frames of how many bytes
// they brought that had nothing new in them: what the nudges cost (a frame
// with something new would have gone out anyway, a little later).
func (n *nudger) stats() (nudges, frames int, bytes int64) {
	if n == nil {
		return 0, 0, 0
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.nudges, n.own, n.ownBytes
}

func (n *nudger) fireLocked(now time.Time) {
	if !n.on || n.nudge == nil {
		return
	}
	if d := nudgeGap - now.Sub(n.last); d > 0 {
		n.armLocked(d)
		return
	}
	n.last = now
	n.phase++
	n.nudges++
	n.nudge()
	if d := n.delays(); n.phase < len(d) {
		n.armLocked(d[n.phase])
	} else {
		n.gen++ // the round is over
	}
}

func (n *nudger) armLocked(d time.Duration) {
	n.gen++
	gen := n.gen
	time.AfterFunc(d, func() {
		n.mu.Lock()
		defer n.mu.Unlock()
		if gen == n.gen {
			n.fireLocked(time.Now())
		}
	})
}
