//go:build windows

package host

import (
	"math"
	"strings"
	"time"

	"palmdesk/internal/win"
)

// ScrollPatternSelfTest plays the "fast" two-finger swipe up of
// WheelSelfTest (600 px in 0.3 s, released at 2000 px/s) into the window
// under the pointer as other kinds of input, to compare how apps move (a
// page that logs its scroll position every frame shows it best):
//
//   - notch: whole wheel notches, one each time the fingers have covered
//     a notch's distance, then the PC's glide as notches too (a mouse
//     wheel's input, which apps animate);
//   - touch: one touch contact under the pointer dragged with the fingers
//     and lifted (the app follows it and glides on by itself);
//     touch-down, touch-right, touch-left drag the other ways (a browser
//     must not reload or go back on them);
//   - measure: a touch dragged 100 px up slowly and called off: how much
//     of it the browser keeps as its touch slop.
func ScrollPatternSelfTest(kind string, scale int, logf func(string, ...any)) {
	const n, step, gap, release = 20, -30.0, 15 * time.Millisecond, -2000.0
	g := 1.2 / (math.Max(float64(scale), 100) / 100) // wheel units per pixel
	kind, dir, _ := strings.Cut(kind, "-")
	if kind == "notch" {
		var acc float64
		sent := 0
		emit := func(px float64) {
			acc += px * g // fingers up (px < 0): the page goes up (wheel down)
			for math.Abs(acc) >= 120 {
				d := int32(120)
				if acc < 0 {
					d = -120
				}
				_ = win.MouseWheel(d, 0)
				acc -= float64(d)
				sent++
			}
		}
		for i := 0; i < n; i++ {
			emit(step)
			time.Sleep(gap)
		}
		v, last := release, time.Now()
		for math.Abs(v) >= 25 {
			time.Sleep(wheelTick)
			now := time.Now()
			dt := now.Sub(last).Seconds()
			last = now
			emit(v * dt)
			v *= math.Exp(-dt / glideTau)
		}
		logf("notches sent: %d", sent)
		return
	}
	if kind != "touch" && kind != "measure" {
		logf("unknown pattern %q", kind)
		return
	}
	t, err := win.NewTouch()
	if err != nil {
		logf("touch: %v", err)
		return
	}
	defer t.Close()
	for _, m := range win.Monitors() {
		if m.Primary {
			t.SetRect(m.Rect)
		}
	}
	_, _, x0, y0 := win.Cursor()
	defer func() {
		time.Sleep(80 * time.Millisecond)
		_ = win.MouseMove(x0, y0)
	}()
	x, y := x0, y0
	_ = t.EventAt("d", 1, x, y)
	if kind == "measure" {
		// measure: 100 px slowly, still for 0.4 s, called off.
		// measure-up / measure-cancel: 400 px at 625 px/s, still for 0.1 s,
		// lifted or called off (does the page move on after a stop?).
		steps, by, every, rest, end := 10, int32(10), 30*time.Millisecond, 400*time.Millisecond, "c"
		switch dir {
		case "up":
			steps, every, rest, end = 40, 16*time.Millisecond, 100*time.Millisecond, "u"
		case "cancel":
			steps, every, rest = 40, 16*time.Millisecond, 100*time.Millisecond
		}
		for i := 0; i < steps; i++ {
			time.Sleep(every)
			y -= by
			_ = t.EventAt("m", 1, x, y)
		}
		time.Sleep(rest)
		_ = t.EventAt(end, 1, x, y)
		logf("dragged %d px, then %q", y0-y, end)
		time.Sleep(1500 * time.Millisecond)
		return
	}
	sx, sy := int32(0), int32(step) // up; down, right, left
	moves, every := n, gap
	switch dir {
	case "down":
		sy = -int32(step)
	case "right":
		sx, sy = -int32(step), 0
	case "left":
		sx, sy = int32(step), 0
	case "flick": // what a touchscreen gives for WheelSelfTest's flick: 400 px in 64 ms
		sy, moves, every = -50, 8, 8*time.Millisecond
	}
	for i := 0; i < moves; i++ {
		time.Sleep(every)
		x += sx
		y += sy
		if err := t.EventAt("m", 1, x, y); err != nil {
			logf("touch: %v", err)
		}
	}
	time.Sleep(every)
	_ = t.EventAt("u", 1, x, y)
	time.Sleep(2500 * time.Millisecond) // the app's own glide
}
