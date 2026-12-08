//go:build windows

package host

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The nudger works by the clock: a frame that comes within nudgeWindow of a
// nudge is the nudge's, and the nudges of a round go out on timers. Its
// tests run in a synctest bubble, where time.Now, time.Sleep and
// time.AfterFunc keep a clock of their own that moves only once every
// goroutine of the test waits: the frame a fake nudge brings 15 ms after it
// comes 15 ms after it, and a test that sleeps through a round has seen all
// of it, however busy the machine is. On the machine's own clock, test runs
// beside others had such a frame come later than nudgeWindow, taken for a
// frame of a change of its own, which started another round ("9 nudges in
// the first round, want 5", "14 nudges after the second round, want 10",
// "15 nudges for 10 frames 100 ms apart").

// A round of nudges after a frame: five of them, each answered by an empty
// frame that must not start another round; then nothing until the next
// frame with something in it.
func TestNudgerRounds(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var n *nudger
		count := 0
		n = newNudger(func() {
			mu.Lock()
			count++
			mu.Unlock()
			// The screen is composed again: an almost empty frame comes out.
			time.AfterFunc(15*time.Millisecond, func() { n.frame(100, time.Now()) })
		})
		nudges := func() int {
			mu.Lock()
			defer mu.Unlock()
			return count
		}
		n.frame(5000, time.Now())
		if got := nudges(); got != 0 {
			t.Fatalf("%d nudges before anyone watches", got)
		}
		n.start() // the phone starts to watch
		time.Sleep(900 * time.Millisecond)
		if got := nudges(); got != len(nudgeAfter) {
			t.Fatalf("%d nudges in the first round, want %d", got, len(nudgeAfter))
		}
		time.Sleep(300 * time.Millisecond)
		if got := nudges(); got != len(nudgeAfter) {
			t.Fatalf("nudging went on after the round: %d", got)
		}
		// A frame with content, long after the last nudge: a new round.
		n.frame(5000, time.Now())
		time.Sleep(900 * time.Millisecond)
		if got := nudges(); got != 2*len(nudgeAfter) {
			t.Fatalf("%d nudges after the second round, want %d", got, 2*len(nudgeAfter))
		}
		// Nobody watches: frames start nothing.
		n.pause()
		n.frame(5000, time.Now())
		time.Sleep(100 * time.Millisecond)
		if got := nudges(); got != 2*len(nudgeAfter) {
			t.Fatalf("a nudge while paused: %d", got)
		}
	})
}

// A screen that changes ten times a second: one nudge for each of its
// frames, not a whole round.
func TestNudgerOnASteadyScreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var n *nudger
		count := 0
		n = newNudger(func() {
			mu.Lock()
			count++
			mu.Unlock()
			time.AfterFunc(15*time.Millisecond, func() { n.frame(100, time.Now()) })
		})
		n.start()
		time.Sleep(900 * time.Millisecond) // the first round, to its end
		mu.Lock()
		before := count
		mu.Unlock()
		const frames = 10
		for i := 0; i < frames; i++ {
			n.frame(3000, time.Now())
			time.Sleep(100 * time.Millisecond)
		}
		mu.Lock()
		got := count - before
		mu.Unlock()
		// The first of them starts a whole round (the screen was still before).
		if got < frames || got > frames+3 {
			t.Fatalf("%d nudges for %d frames 100 ms apart, want about one each", got, frames)
		}
	})
}

// While the screen keeps moving, every nudge's frame carries content: the
// nudges keep coming quickly, and stop once the frames come out empty.
func TestNudgerFollowsMotion(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var mu sync.Mutex
		var n *nudger
		count := 0
		moving := true
		n = newNudger(func() {
			mu.Lock()
			count++
			size := 100
			if moving {
				size = 6000
			}
			mu.Unlock()
			time.AfterFunc(15*time.Millisecond, func() { n.frame(size, time.Now()) })
		})
		n.start()
		n.frame(100, time.Now().Add(-time.Second)) // what an empty frame looks like
		time.Sleep(600 * time.Millisecond)
		mu.Lock()
		during := count
		moving = false
		mu.Unlock()
		if during < 12 {
			t.Fatalf("%d nudges in 0.6 s of motion, want one about every 35 ms", during)
		}
		time.Sleep(1200 * time.Millisecond)
		mu.Lock()
		after := count - during
		mu.Unlock()
		if after > len(nudgeAfter)+1 {
			t.Fatalf("%d nudges after the motion stopped, want at most %d", after, len(nudgeAfter)+1)
		}
		time.Sleep(300 * time.Millisecond)
		mu.Lock()
		defer mu.Unlock()
		if count-during != after {
			t.Fatalf("nudging went on: %d more", count-during-after)
		}
	})
}

// A session that starts on a busy screen has seen no still frame yet: the
// smallest frame so far has content in it, and one a little bigger that
// follows a nudge must not pass for a frame with nothing new.
func TestNudgerKnowsAStillFrameByTheScreen(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		n := newNudger(func() {})
		n.setArea(1100 * 2300)
		n.start() // a nudge now
		n.frame(9000, time.Now().Add(-time.Second))
		n.frame(8000, time.Now().Add(-time.Second))
		n.mu.Lock()
		n.last = time.Now() // as if a nudge had just gone out
		n.mu.Unlock()
		n.frame(8500, time.Now())
		if _, own, _ := n.stats(); own != 0 {
			t.Fatalf("a frame of 8.5 KB counted as one with nothing new (%d)", own)
		}
		n.mu.Lock()
		n.last = time.Now()
		n.mu.Unlock()
		n.frame(700, time.Now())
		if _, own, bytes := n.stats(); own != 1 || bytes != 700 {
			t.Fatalf("a still frame after a nudge: counted %d, %d bytes", own, bytes)
		}
	})
}
