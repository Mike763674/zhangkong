//go:build windows

package win

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

// clipPlay plays the clipboard and the keyboard for a paste chain: what is
// on the clipboard, its sequence number, and what goes wrong next.
type clipPlay struct {
	t        *testing.T
	text     string // what is on the clipboard ("" for nothing)
	seqNow   uintptr
	snapBusy int    // the next snapshots that find the clipboard busy
	snapErr  error  // what the next snapshot returns, having saved nothing
	snapping func() // called in each snapshot (one that takes long, or does not end)
	ownBusy  int    // the next own calls that do not get clipOwn in time
	busy     int    // the next sets and put-backs that find the clipboard busy
	setErr   error  // what the next set returns after emptying the clipboard
	pressErr error  // what the next Ctrl+V returns
	snaps    int
	sets     int      // sets that changed the clipboard
	pressed  []string // what was on the clipboard at each Ctrl+V
	timers   []timer
	clock    time.Time       // the time now (moved on by snapping, looked)
	looked   func()          // called after each look at the clock (what goes on, or by, before the next)
	wait     time.Duration   // how long a paste waits (pasteWait if 0)
	waits    []time.Duration // how long each own call was to wait at most
	logs     []string        // lines written to the log
	inOwn    bool            // in an own call
	did      []string        // what the own call going on did so far
	owned    []string        // what each own call did, in order: "seq snapshot set", "busy"
}

type timer struct {
	d time.Duration
	f func()
}

// copy is someone copying text.
func (c *clipPlay) copy(s string) { c.text, c.seqNow = s, c.seqNow+1 }

// inside notes a call of the clipboard's, which is to be in an own call.
func (c *clipPlay) inside(what string) {
	if !c.inOwn {
		c.t.Errorf("%s outside own", what)
	}
	c.did = append(c.did, what)
}

func (c *clipPlay) io() pasteIO {
	wait := c.wait
	if wait == 0 {
		wait = pasteWait
	}
	return pasteIO{
		own: func(d time.Duration, f func()) error {
			if c.inOwn {
				c.t.Error("own in own")
				return nil
			}
			c.waits = append(c.waits, d)
			if c.ownBusy > 0 {
				c.ownBusy--
				c.owned = append(c.owned, "busy")
				return fmt.Errorf("%w: in use by this program for over %v", errClipboardBusy, d)
			}
			c.inOwn, c.did = true, nil
			f()
			c.inOwn = false
			c.owned = append(c.owned, strings.Join(c.did, " "))
			return nil
		},
		snapshot: func() ([]clipItem, error) {
			c.inside("snapshot")
			c.snaps++
			if c.snapping != nil {
				c.snapping()
			}
			if c.snapBusy > 0 {
				c.snapBusy--
				return nil, errClipboardBusy
			}
			if err := c.snapErr; err != nil {
				c.snapErr = nil
				return nil, err
			}
			if c.text == "" {
				return nil, nil
			}
			return []clipItem{{cfUnicodeText, []byte(c.text)}}, nil
		},
		seq: func() uintptr {
			c.inside("seq")
			return c.seqNow
		},
		set: func(s string) (uintptr, error) {
			c.inside("set")
			if c.busy > 0 {
				c.busy--
				return c.seqNow, errClipboardBusy
			}
			c.sets++
			if err := c.setErr; err != nil {
				c.setErr = nil
				c.copy("") // emptied, the text not on
				return c.seqNow, err
			}
			c.copy(s)
			return c.seqNow, nil
		},
		press: func() error {
			if err := c.pressErr; err != nil {
				c.pressErr = nil
				return err
			}
			c.pressed = append(c.pressed, c.text)
			return nil
		},
		putBack: func(seq uintptr, saved []clipItem) error {
			c.inside("putBack")
			if c.busy > 0 {
				c.busy--
				return errClipboardBusy
			}
			if c.seqNow != seq {
				return nil
			}
			switch len(saved) {
			case 0:
				c.copy("") // emptied, as it was
			case 1:
				c.copy(string(saved[0].data))
			default:
				c.t.Fatalf("put back %d items", len(saved))
			}
			return nil
		},
		after: func(d time.Duration, f func()) { c.timers = append(c.timers, timer{d, f}) },
		now: func() time.Time {
			now := c.clock
			if f := c.looked; f != nil {
				f()
			}
			return now
		},
		wait: wait,
		logf: func(format string, a ...any) { c.logs = append(c.logs, fmt.Sprintf(format, a...)) },
	}
}

// fire runs the timers set so far, in order (those they set are left).
func (c *clipPlay) fire() {
	ts := c.timers
	c.timers = nil
	for _, tm := range ts {
		tm.f()
	}
}

// A paste puts the text on, presses Ctrl+V and puts the clipboard back
// pasteKeep later; one that cannot write the clipboard or press Ctrl+V
// leaves the chain as it should be: a busy clipboard changes nothing (a
// chain on still puts back what was there before it, a chain that was to
// begin does not), and a clipboard the paste did change is put back all
// the same. A clipboard too busy to be saved is not written over: an
// empty one is put back empty, but one that could not be read is not put
// back as empty.
func TestPasteChain(t *testing.T) {
	boom := errors.New("SendInput: access denied")
	state := func(t *testing.T, p *pasteChain, pending bool) {
		t.Helper()
		if p.pending != pending || (p.saved != nil) != pending {
			t.Fatalf("pending %v with %d saved items, want pending %v", p.pending, len(p.saved), pending)
		}
	}

	t.Run("one paste", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		if err := p.paste("a\nb", c.io()); err != nil || len(c.pressed) != 1 || c.pressed[0] != "a\nb" {
			t.Fatalf("%v, pressed with %q", err, c.pressed)
		}
		if len(c.timers) != 1 || c.timers[0].d != pasteKeep {
			t.Fatalf("timers %v", c.timers)
		}
		c.fire()
		if c.text != "user's" {
			t.Errorf("put back %q", c.text)
		}
		state(t, p, false)
		// The paste waits for clipOwn what is left of pasteWait, here all of
		// it (no time went by on its lock: see the next), the put-back no
		// longer than it pauses between tries.
		if want := []time.Duration{pasteWait, putBackPause}; !slices.Equal(c.waits, want) {
			t.Errorf("own calls waited %v, want %v", c.waits, want)
		}
		if len(c.logs) != 0 {
			t.Errorf("logged %q", c.logs)
		}
	})

	// pasteWait is how long a paste waits for its lock and clipOwn together:
	// what went by on its lock (an earlier paste held it) is not waited for
	// clipOwn again. Waited for in full each, the two would come to twice
	// pasteWait, as long as the host waits before it tells the phone that its
	// input is slow (inputSlow in internal/host).
	t.Run("clipOwn waited for what is left of pasteWait", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		// An earlier paste holds the lock, and lets go of it 2 s after this one
		// began (looked at the clock): a paste that takes the time it began
		// only once it has the lock does not get it, and gives up.
		p.mu.Lock()
		c.looked = func() {
			c.looked = nil
			c.clock = c.clock.Add(2 * time.Second)
			p.mu.Unlock()
		}
		if err := p.paste("a\nb", c.io()); err != nil || len(c.pressed) != 1 {
			t.Fatalf("%v, pressed %q", err, c.pressed)
		}
		if want := []time.Duration{pasteWait - 2*time.Second}; !slices.Equal(c.waits, want) {
			t.Errorf("own calls waited %v, want %v", c.waits, want)
		}
		c.fire()
		if c.text != "user's" {
			t.Errorf("put back %q", c.text)
		}
		state(t, p, false)
	})

	t.Run("two in a row", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		_ = p.paste("c\nd", c.io())
		if c.snaps != 1 {
			t.Errorf("%d snapshots, want 1: the second is of the first's text", c.snaps)
		}
		c.fire()
		if c.text != "user's" {
			t.Errorf("put back %q", c.text)
		}
		state(t, p, false)
	})

	// The clipboard watcher (clipboardChange) holds clipOwn while it has
	// the clipboard open: the clipboard is saved under it with the text put
	// on, so that the watcher does not make the snapshot find it busy.
	t.Run("saved and written over in one go", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		_ = p.paste("c\nd", c.io())
		c.copy("copied since")
		_ = p.paste("e\nf", c.io())
		c.fire()
		want := []string{"snapshot set", "seq set", "seq snapshot set", "putBack"}
		if !slices.Equal(c.owned, want) {
			t.Errorf("own calls %q, want %q", c.owned, want)
		}
		if c.text != "copied since" {
			t.Errorf("put back %q", c.text)
		}
	})

	t.Run("busy at the snapshot: nothing begins", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's", snapBusy: 1}, &pasteChain{}
		err := p.paste("a\nb", c.io())
		if !errors.Is(err, errClipboardBusy) {
			t.Fatalf("%v", err)
		}
		// Not written over: put back from nothing, it would be emptied.
		if c.sets != 0 || c.text != "user's" || len(c.pressed) != 0 || len(c.timers) != 0 {
			t.Fatalf("%d sets, %q on the clipboard, pressed %q, %d timers", c.sets, c.text, c.pressed, len(c.timers))
		}
		state(t, p, false)
		// The next paste, the clipboard free again, saves it and puts it back.
		if err := p.paste("c\nd", c.io()); err != nil || len(c.pressed) != 1 {
			t.Fatalf("%v, pressed %q", err, c.pressed)
		}
		c.fire()
		if c.snaps != 2 || c.text != "user's" {
			t.Errorf("%d snapshots, put back %q", c.snaps, c.text)
		}
		state(t, p, false)
	})

	t.Run("busy at the snapshot of a chain begun anew", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.copy("copied since")
		c.snapBusy = 1
		if err := p.paste("c\nd", c.io()); !errors.Is(err, errClipboardBusy) {
			t.Fatalf("%v", err)
		}
		if c.sets != 1 || c.text != "copied since" || len(c.pressed) != 1 {
			t.Fatalf("%d sets, %q on the clipboard, pressed %q", c.sets, c.text, c.pressed)
		}
		state(t, p, false) // the first chain is over: what it saved is not what to put back
		c.fire()
		if c.text != "copied since" || len(c.timers) != 0 {
			t.Errorf("after the first's put-back: %q, %d timers", c.text, len(c.timers))
		}
	})

	t.Run("an empty clipboard is put back empty", func(t *testing.T) {
		c, p := &clipPlay{t: t}, &pasteChain{}
		if err := p.paste("a\nb", c.io()); err != nil || len(c.pressed) != 1 || c.pressed[0] != "a\nb" {
			t.Fatalf("%v, pressed %q", err, c.pressed)
		}
		seq := c.seqNow
		c.fire()
		if c.text != "" || c.seqNow != seq+1 {
			t.Errorf("not put back empty: %q, sequence number %d after %d", c.text, c.seqNow, seq)
		}
		state(t, p, false)
	})

	t.Run("busy at the first: nothing begins", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's", busy: 1}, &pasteChain{}
		if err := p.paste("a\nb", c.io()); !errors.Is(err, errClipboardBusy) {
			t.Fatalf("%v", err)
		}
		if len(c.pressed) != 0 || len(c.timers) != 0 {
			t.Fatalf("pressed %q, %d timers", c.pressed, len(c.timers))
		}
		state(t, p, false)
		// What was copied since is what the next paste saves.
		c.copy("copied since")
		_ = p.paste("c\nd", c.io())
		c.fire()
		if c.snaps != 2 || c.text != "copied since" {
			t.Errorf("%d snapshots, put back %q", c.snaps, c.text)
		}
	})

	t.Run("busy at the second: the first's put-back stands", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.busy = 1
		if err := p.paste("c\nd", c.io()); !errors.Is(err, errClipboardBusy) {
			t.Fatalf("%v", err)
		}
		if len(c.timers) != 1 {
			t.Fatalf("%d timers", len(c.timers))
		}
		c.fire()
		if c.text != "user's" {
			t.Errorf("put back %q", c.text)
		}
		state(t, p, false)
	})

	t.Run("Ctrl+V fails", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's", pressErr: boom}, &pasteChain{}
		if err := p.paste("a\nb", c.io()); err != boom {
			t.Fatalf("%v", err)
		}
		state(t, p, true)
		c.fire()
		if c.text != "user's" {
			t.Errorf("put back %q", c.text)
		}
		state(t, p, false)
		// The next paste saves the clipboard anew.
		c.copy("copied since")
		_ = p.paste("c\nd", c.io())
		c.fire()
		if c.snaps != 2 || c.text != "copied since" {
			t.Errorf("%d snapshots, put back %q", c.snaps, c.text)
		}
	})

	t.Run("Ctrl+V fails at the second", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.pressErr = boom
		if err := p.paste("c\nd", c.io()); err != boom {
			t.Fatalf("%v", err)
		}
		c.fire() // the first's put-back gives way to the second's
		if c.text != "user's" || len(c.timers) != 0 {
			t.Errorf("put back %q, %d timers left", c.text, len(c.timers))
		}
		state(t, p, false)
	})

	t.Run("the text goes on in part", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's", setErr: errors.New("SetClipboardData: not enough memory")}, &pasteChain{}
		if err := p.paste("a\nb", c.io()); err == nil || len(c.pressed) != 0 {
			t.Fatalf("%v, pressed %q", err, c.pressed)
		}
		c.fire()
		if c.text != "user's" {
			t.Errorf("put back %q", c.text)
		}
		state(t, p, false)
	})

	t.Run("copied between two pastes", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.copy("copied since")
		_ = p.paste("c\nd", c.io())
		c.fire()
		if c.snaps != 2 || c.text != "copied since" {
			t.Errorf("%d snapshots, put back %q", c.snaps, c.text)
		}
		state(t, p, false)
	})

	t.Run("copied before the put-back", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.copy("copied since")
		c.fire()
		if c.text != "copied since" {
			t.Errorf("put back over what was copied: %q", c.text)
		}
		state(t, p, false)
	})

	t.Run("busy at the put-back", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.busy = 2
		c.fire()
		c.fire()
		if c.text != "a\nb" || len(c.timers) != 1 || c.timers[0].d != putBackPause {
			t.Fatalf("after two busy put-backs: %q, timers %v", c.text, c.timers)
		}
		// A paste meanwhile goes on with the chain.
		_ = p.paste("c\nd", c.io())
		c.fire()
		if c.snaps != 1 || c.text != "user's" {
			t.Errorf("%d snapshots, put back %q", c.snaps, c.text)
		}
		state(t, p, false)
	})

	// Given up on, the put-back says so in the log, once, and why; not what
	// was on the clipboard, nor the text.
	t.Run("busy at every put-back", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.busy = 1 + putBackTries
		for i := 0; i <= putBackTries; i++ {
			if len(c.logs) != 0 {
				t.Fatalf("logged after %d tries: %q", i, c.logs)
			}
			c.fire()
		}
		if len(c.timers) != 0 {
			t.Errorf("still trying after %d tries", 1+putBackTries)
		}
		state(t, p, false)
		if len(c.logs) != 1 || !strings.Contains(c.logs[0], "gave up putting back") || !strings.Contains(c.logs[0], "clipboard busy at all 4 tries") {
			t.Fatalf("logged %q", c.logs)
		}
		if strings.Contains(c.logs[0], "user's") || strings.Contains(c.logs[0], "a\nb") {
			t.Errorf("the log has what was on the clipboard: %q", c.logs[0])
		}
	})

	t.Run("put back at the last try: nothing logged", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.busy = putBackTries
		for i := 0; i <= putBackTries; i++ {
			c.fire()
		}
		if c.text != "user's" || len(c.timers) != 0 || len(c.logs) != 0 {
			t.Errorf("put back %q, %d timers, logged %q", c.text, len(c.timers), c.logs)
		}
		state(t, p, false)
	})

	// A clipboard that holds what cannot be saved whole (a picture too big,
	// formats that are not memory) is not written over, as one too busy to
	// be saved: put back from what was saved, it would lose what is there.
	t.Run("what is on it cannot be saved whole: nothing begins", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's", snapErr: fmt.Errorf("%w: CF_DIB (300 MB) is too big", errClipboardUnsaved)}, &pasteChain{}
		err := p.paste("a\nb", c.io())
		if !errors.Is(err, ErrNotPasted) || !errors.Is(err, errClipboardUnsaved) {
			t.Fatalf("%v", err)
		}
		if c.sets != 0 || c.text != "user's" || len(c.pressed) != 0 || len(c.timers) != 0 {
			t.Fatalf("%d sets, %q on the clipboard, pressed %q, %d timers", c.sets, c.text, c.pressed, len(c.timers))
		}
		state(t, p, false)
	})

	// A paste whose saving of the clipboard took past pasteLate pastes
	// nothing: the host has given up on it, or is about to, and gone on
	// with the input after it.
	t.Run("too late: nothing begins", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		c.snapping = func() { c.clock = c.clock.Add(pasteLate + time.Millisecond) }
		err := p.paste("a\nb", c.io())
		if !errors.Is(err, ErrNotPasted) || !errors.Is(err, errPasteLate) {
			t.Fatalf("%v", err)
		}
		if c.snaps != 1 || c.sets != 0 || c.text != "user's" || len(c.pressed) != 0 || len(c.timers) != 0 {
			t.Fatalf("%d snapshots, %d sets, %q on the clipboard, pressed %q, %d timers", c.snaps, c.sets, c.text, c.pressed, len(c.timers))
		}
		state(t, p, false)
	})

	t.Run("just in time", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		c.snapping = func() { c.clock = c.clock.Add(pasteLate) }
		if err := p.paste("a\nb", c.io()); err != nil || len(c.pressed) != 1 {
			t.Fatalf("%v, pressed %q", err, c.pressed)
		}
		c.fire()
		if c.text != "user's" {
			t.Errorf("put back %q", c.text)
		}
	})

	t.Run("too late in a chain begun anew: the one before is over", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.copy("copied since")
		c.snapping = func() { c.clock = c.clock.Add(pasteLate + time.Second) }
		if err := p.paste("c\nd", c.io()); !errors.Is(err, errPasteLate) {
			t.Fatalf("%v", err)
		}
		state(t, p, false)
		c.fire()
		if c.text != "copied since" || len(c.pressed) != 1 || len(c.timers) != 0 {
			t.Errorf("%q on the clipboard, pressed %q, %d timers", c.text, c.pressed, len(c.timers))
		}
	})

	// clipOwn not had in time (the clipboard watcher reading a copy that
	// its program is slow to make, say): nothing is looked at or changed.
	t.Run("clipOwn held at the first: nothing begins", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's", ownBusy: 1}, &pasteChain{}
		err := p.paste("a\nb", c.io())
		if !errors.Is(err, ErrNotPasted) || !errors.Is(err, errClipboardBusy) {
			t.Fatalf("%v", err)
		}
		if c.snaps != 0 || c.sets != 0 || len(c.pressed) != 0 || len(c.timers) != 0 {
			t.Fatalf("%d snapshots, %d sets, pressed %q, %d timers", c.snaps, c.sets, c.pressed, len(c.timers))
		}
		state(t, p, false)
	})

	t.Run("clipOwn held at the second: the first's put-back stands", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.ownBusy = 1
		if err := p.paste("c\nd", c.io()); !errors.Is(err, ErrNotPasted) || !errors.Is(err, errClipboardBusy) {
			t.Fatalf("%v", err)
		}
		state(t, p, true)
		c.fire()
		if c.text != "user's" || len(c.pressed) != 1 || len(c.timers) != 0 {
			t.Errorf("put back %q, pressed %q, %d timers", c.text, c.pressed, len(c.timers))
		}
		state(t, p, false)
	})

	t.Run("clipOwn held at the put-back: tried again", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.ownBusy = 2
		c.fire()
		c.fire()
		if c.text != "a\nb" || len(c.timers) != 1 || c.timers[0].d != putBackPause {
			t.Fatalf("after two put-backs without clipOwn: %q, timers %v", c.text, c.timers)
		}
		c.fire()
		if c.text != "user's" || len(c.timers) != 0 || len(c.logs) != 0 {
			t.Errorf("put back %q, %d timers, logged %q", c.text, len(c.timers), c.logs)
		}
		if want := []string{"snapshot set", "busy", "busy", "putBack"}; !slices.Equal(c.owned, want) {
			t.Errorf("own calls %q, want %q", c.owned, want)
		}
		state(t, p, false)
	})

	t.Run("clipOwn held at every put-back", func(t *testing.T) {
		c, p := &clipPlay{t: t, text: "user's"}, &pasteChain{}
		_ = p.paste("a\nb", c.io())
		c.ownBusy = 1 + putBackTries
		for i := 0; i <= putBackTries; i++ {
			c.fire()
		}
		if len(c.timers) != 0 || len(c.logs) != 1 || !strings.Contains(c.logs[0], "in use by this program") {
			t.Errorf("%d timers, logged %q", len(c.timers), c.logs)
		}
		state(t, p, false)
	})
}

// A paste stuck saving what is on the clipboard (its program does not make
// a format, and GetClipboardData does not come back) holds up a paste after
// it no longer than pasteWait: that one gives up, looking at nothing,
// changing nothing, and says so (ErrNotPasted). Once back, the stuck one
// pastes if it is still in time, and pastes nothing if not (pasteLate).
func TestPasteWaitsForAnEarlierOneOnlySoLong(t *testing.T) {
	for _, back := range []time.Duration{time.Second, pasteLate + time.Second} {
		t.Run(fmt.Sprintf("back after %v", back), func(t *testing.T) {
			c, p := &clipPlay{t: t, text: "user's", wait: 50 * time.Millisecond}, &pasteChain{}
			stuck, release := make(chan struct{}), make(chan struct{})
			c.snapping = func() {
				c.snapping = nil
				close(stuck)
				<-release
				c.clock = c.clock.Add(back)
			}
			first := make(chan error, 1)
			go func() { first <- p.paste("a\nb", c.io()) }()
			<-stuck
			t0 := time.Now()
			err := p.paste("c\nd", c.io())
			if took := time.Since(t0); !errors.Is(err, ErrNotPasted) || !errors.Is(err, errPasteBusy) || took < c.wait {
				t.Errorf("the second paste: %v, after %v", err, took)
			}
			if c.snaps != 1 || c.sets != 0 || len(c.pressed) != 0 || len(c.timers) != 0 {
				t.Errorf("the second paste did something: %d snapshots, %d sets, pressed %q, %d timers", c.snaps, c.sets, c.pressed, len(c.timers))
			}
			close(release)
			err = <-first
			if back <= pasteLate {
				if err != nil || !slices.Equal(c.pressed, []string{"a\nb"}) {
					t.Fatalf("the first paste, back in time: %v, pressed %q", err, c.pressed)
				}
				c.fire()
			} else {
				if !errors.Is(err, ErrNotPasted) || !errors.Is(err, errPasteLate) {
					t.Fatalf("the first paste, back too late: %v", err)
				}
				if c.sets != 0 || len(c.pressed) != 0 || len(c.timers) != 0 {
					t.Fatalf("the first paste, back too late: %d sets, pressed %q, %d timers", c.sets, c.pressed, len(c.timers))
				}
			}
			if c.text != "user's" || p.pending {
				t.Errorf("in the end: %q on the clipboard, a chain on: %v", c.text, p.pending)
			}
		})
	}
}

// lockWithin takes a free lock at once, gives up on a held one after the
// time it is given (not before), and takes one let go of meanwhile.
func TestLockWithin(t *testing.T) {
	var mu sync.Mutex
	if !lockWithin(&mu, 0) {
		t.Fatal("a free lock was not taken")
	}
	for _, d := range []time.Duration{-time.Second, 0, 30 * time.Millisecond} {
		t0 := time.Now()
		if lockWithin(&mu, d) {
			t.Fatalf("a held lock was taken (waiting %v)", d)
		}
		if took := time.Since(t0); took < d {
			t.Errorf("gave up after %v, given %v", took, d)
		}
	}
	go func() {
		time.Sleep(20 * time.Millisecond)
		mu.Unlock()
	}()
	if !lockWithin(&mu, time.Minute) {
		t.Fatal("a lock let go of was not taken")
	}
	mu.Unlock()
}

// ownClipboard waits for clipOwn no longer than it is told to: held (by
// the clipboard watcher reading a copy that its program does not make, or
// by a paste saving one), it gives up as on a busy clipboard, without
// running what it was to run, once what it was told is over; at once when
// told to wait for nothing, or less (a paste whose wait for its own lock
// took all of pasteWait). Not after clipOwnWait, which only the shares are
// told: a paste would wait for clipOwn that long after its lock, not what
// is left of pasteWait, and a put-back would hold pasteChain's lock that
// long, not putBackPause.
func TestOwnClipboard(t *testing.T) {
	for _, wait := range []time.Duration{30 * time.Millisecond, 0, -time.Second} {
		var (
			err error
			ran bool
		)
		// clipOwnWait is 2 s meanwhile: one that waited that, not what it
		// was told, is back too late (and within backWithin, to say so).
		calls, took := clipOwnHeld(t, 2*time.Second, func() { err = ownClipboard(wait, func() { ran = true }) })
		if !errors.Is(err, errClipboardBusy) || ran || calls != 0 {
			t.Fatalf("told to wait %v, with clipOwn held: %v, ran %v, %d calls", wait, err, ran, calls)
		}
		// It waited what it was told: not less, nor much more (a second to
		// spare on a machine busy with other work), and says so. Told to
		// wait for nothing, or less, it is back at once (atOnce).
		told := max(wait, 0)
		most := told + time.Second
		if told == 0 {
			most = atOnce
		}
		if took < told || took > most || !strings.Contains(err.Error(), " "+told.String()) {
			t.Errorf("told to wait %v: %v after %v, want after %v to %v", wait, err, took, told, most)
		}
	}
	ran := false
	if err := ownClipboard(30*time.Millisecond, func() {
		ran = true
		if clipOwn.TryLock() {
			clipOwn.Unlock()
			t.Error("ran without clipOwn held")
		}
	}); err != nil || !ran {
		t.Fatalf("with clipOwn free: %v, ran %v", err, ran)
	}
	if !clipOwn.TryLock() {
		t.Fatal("clipOwn left held")
	}
	clipOwn.Unlock()
}
