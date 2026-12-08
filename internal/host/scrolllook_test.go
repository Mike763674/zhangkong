//go:build windows

package host

import (
	"testing"
	"time"

	"palmdesk/internal/win"
)

var testPage = win.ScrollTarget{Touch: true, Exe: "browser", Class: "test"}

// A gesture whose look takes longer than lookFor goes as the plain wheel,
// not as the gesture before it went: a web page's contact would go down
// where that one's pointer was, maybe over another window.
func TestScrollSlowLookIsThePlainWheel(t *testing.T) {
	w := &wheelScroller{}
	w.beginLocked(10, 10)
	w.found(w.gen, testPage, win.RECT{Right: 1000, Bottom: 800})
	if !w.target.Touch || w.lookAt != [2]int32{10, 10} {
		t.Fatalf("the first gesture: target %+v at %v", w.target, w.lookAt)
	}
	w.lifted = true
	w.logGestureLocked()

	w.beginLocked(500, 400)
	if w.target != (win.ScrollTarget{}) || w.tRect != (win.RECT{}) {
		t.Errorf("a new gesture keeps the last one's target %+v on %+v", w.target, w.tRect)
	}
	if w.lookAt != [2]int32{500, 400} {
		t.Errorf("the new gesture begins at %v, want where the phone has the pointer", w.lookAt)
	}
	w.pendY = 400
	now := w.lookSince.Add(lookFor + time.Millisecond)
	ops, wy, _, _ := w.tickLocked(now, 0.05, 100)
	if len(ops) != 0 || wy == 0 {
		t.Errorf("after lookFor: %d contact operations and %d wheel units; want the wheel", len(ops), wy)
	}
}

func TestScrollLateLook(t *testing.T) {
	r := win.RECT{Right: 1000, Bottom: 800}
	begin := func() *wheelScroller {
		w := &wheelScroller{}
		w.beginLocked(300, 200)
		w.pendY = 400
		w.tickLocked(w.lookSince.Add(lookFor+time.Millisecond), 0.05, 100) // gave up waiting
		if w.looking {
			t.Fatal("still looking after lookFor")
		}
		return w
	}

	// The fingers are still down: it changes over to touch, which goes
	// down where the gesture began.
	w := begin()
	w.found(w.gen, testPage, r)
	if !w.target.Touch || w.tRect != r || w.lookAt != [2]int32{300, 200} {
		t.Errorf("while the fingers are down: target %+v on %+v at %v", w.target, w.tRect, w.lookAt)
	}

	// They lifted: the glide goes on as it began.
	w = begin()
	w.lifted = true
	w.found(w.gen, testPage, r)
	if w.target != (win.ScrollTarget{}) {
		t.Errorf("after the fingers lifted: target %+v", w.target)
	}

	// A later gesture began meanwhile.
	w = begin()
	old := w.gen
	w.beginLocked(600, 100)
	w.found(old, testPage, r)
	if w.target != (win.ScrollTarget{}) || !w.looking {
		t.Errorf("a look of the gesture before: target %+v, looking %v", w.target, w.looking)
	}

	// A contact is down: nothing changes under it.
	w = begin()
	w.tDown = true
	w.found(w.gen, win.ScrollTarget{Terminal: true, RowH: 20, Lines: 3}, r)
	if w.target != (win.ScrollTarget{}) {
		t.Errorf("with a contact down: target %+v", w.target)
	}
}

// Found in time, it counts even when the fingers lifted already (a quick
// flick), as before.
func TestScrollLookInTime(t *testing.T) {
	w := &wheelScroller{}
	w.beginLocked(300, 200)
	w.lifted = true
	w.found(w.gen, testPage, win.RECT{Right: 1000, Bottom: 800})
	if !w.target.Touch || w.looking {
		t.Errorf("in time: target %+v, looking %v", w.target, w.looking)
	}
}

// A gesture that begins while the last one's contact is down calls it off
// and puts the pointer back where that one began.
func TestScrollBeginCallsOffTheContact(t *testing.T) {
	w := &wheelScroller{}
	w.beginLocked(300, 200)
	w.found(w.gen, testPage, win.RECT{Right: 1000, Bottom: 800})
	w.tDown, w.tAt = true, [2]float64{320, 260}
	ops := w.beginLocked(700, 500)
	want := []touchOp{{a: "c", x: 320, y: 260}, {a: "off"}, {a: "back", x: 300, y: 200}}
	if len(ops) != len(want) {
		t.Fatalf("ops %+v, want %+v", ops, want)
	}
	for i := range want {
		if ops[i] != want[i] {
			t.Errorf("op %d: %+v, want %+v", i, ops[i], want[i])
		}
	}
	if w.tDown || w.lookAt != [2]int32{700, 500} {
		t.Errorf("after: contact down %v, gesture at %v", w.tDown, w.lookAt)
	}
}

// The put back after a contact lifts goes through the session's (which
// looks up where the phone has the pointer when the time comes).
func TestScrollBackGoesThroughTheSession(t *testing.T) {
	var got [][2]int32
	w := &wheelScroller{back: func(x, y int32) { got = append(got, [2]int32{x, y}) }}
	w.applyTouch([]touchOp{{a: "back", x: 300, y: 200}})
	if len(got) != 1 || got[0] != [2]int32{300, 200} {
		t.Errorf("put back %v, want [[300 200]]", got)
	}
}
