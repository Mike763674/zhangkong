//go:build windows

package host

import (
	"bufio"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"palmdesk/internal/win"
)

// wheelIn is one wheel input: when it came and how many units.
type wheelIn struct {
	at    time.Duration
	units int
}

// heard is what a full-screen program in Windows Terminal hears of wheel
// inputs (a notch each time 120 units have come one way, the rest dropped)
// and the rows Claude Code makes of the notches.
func heard(in []wheelIn) (notches []time.Duration, rows float64) {
	var cc ccWheel
	base := time.Unix(1_800_000_000, 0)
	acc := 0
	for _, e := range in {
		if (e.units > 0) != (acc > 0) {
			acc = 0
		}
		acc += e.units
		if acc >= 120 || acc <= -120 {
			dir := 1
			if acc < 0 {
				dir = -1
			}
			acc = 0
			notches = append(notches, e.at)
			rows += float64(dir) * cc.rows(dir, base.Add(e.at))
		}
	}
	return notches, rows
}

// fingerMove is finger movement arriving from the phone.
type fingerMove struct {
	at time.Duration
	dy float64
}

// replayApp plays finger movement over a full-screen terminal program into
// a scroller, a step every wheelTick, and returns the wheel inputs it sends
// and what it reckons the program heard.
func replayApp(moves []fingerMove, release float64) (out []wheelIn, notches int, rows float64) {
	w := &wheelScroller{}
	w.target = win.ScrollTarget{Terminal: true, App: true, RowH: 33, Lines: 3, Class: "test"}
	base := time.Unix(1_800_000_000, 0)
	w.active, w.gStart = true, base
	i := 0
	for tick := 1; tick < 5000; tick++ {
		at := time.Duration(tick) * wheelTick
		for i < len(moves) && moves[i].at <= at {
			w.pendY += moves[i].dy
			i++
		}
		if i == len(moves) && !w.lifted {
			// As the "e" event does.
			if math.Abs(release) >= glideMin {
				w.velY, w.gliding = release, true
			}
			w.tRelease = [2]float64{0, release}
			w.lifted = true
		}
		_, wy, _, idle := w.tickLocked(base.Add(at), wheelTick.Seconds(), 175)
		if wy != 0 {
			out = append(out, wheelIn{at, int(wy)})
		}
		if idle && i == len(moves) {
			break
		}
	}
	return out, w.notches, w.rows
}

func TestAppWheelSlowDragKeepsToTheFingers(t *testing.T) {
	// 360 px/s for 2 s (a move every 8 ms): 720 px is 21.8 rows of 33 px.
	var moves []fingerMove
	for i := 0; i < 250; i++ {
		moves = append(moves, fingerMove{time.Duration(i) * 8 * time.Millisecond, 2.88})
	}
	out, notches, rows := replayApp(moves, 0)
	units := 0
	for _, e := range out {
		units += e.units
	}
	if units < 860 || units > 885 { // 720 px * 40/33
		t.Errorf("units sent: %d, want about 872", units)
	}
	if notches != 7 || rows < 14 || rows > 21 {
		t.Errorf("heard %d notches, %.0f rows; want 7 notches of 2 or 3 rows", notches, rows)
	}
	n, r := heard(out)
	if len(n) != notches || r != rows {
		t.Errorf("the scroller reckons %d notches, %.0f rows; the units it sent make %d, %.0f", notches, rows, len(n), r)
	}
	for i := 1; i < len(n); i++ {
		if gap := n[i] - n[i-1]; gap < 250*time.Millisecond || gap > 300*time.Millisecond {
			t.Errorf("notch %d came %v after the last, want an even 275 ms", i, gap)
		}
	}
}

func TestAppWheelFlick(t *testing.T) {
	// 8 moves of 50 px 8 ms apart (6250 px/s), then the fingers lift: 400 px
	// earn 629 units, 5 notches, which go out a picture apart (the last ones
	// just after the fingers have lifted) and stop.
	var moves []fingerMove
	for i := 0; i < 8; i++ {
		moves = append(moves, fingerMove{time.Duration(i) * 8 * time.Millisecond, -50})
	}
	out, notches, rows := replayApp(moves, -6250)
	if notches != 5 || rows > -60 || rows < -80 {
		t.Errorf("a flick: %d notches, %.0f rows; want 5 notches and about 72 rows up", notches, rows)
	}
	n, _ := heard(out)
	for i := 1; i < len(n); i++ {
		if gap := n[i] - n[i-1]; gap < appNotchEvery {
			t.Errorf("notch %d came %v after the last, sooner than %v", i, gap, appNotchEvery)
		}
	}
	if last := out[len(out)-1].at; last > 150*time.Millisecond {
		t.Errorf("wheel input until %v: it should stop soon after the fingers (no glide)", last)
	}
}

// A burst of movement that arrives all at once (a hiccup on the way from
// the phone) still gets all its notches, a picture apart.
func TestAppWheelBurstWaitsItsTurn(t *testing.T) {
	out, notches, _ := replayApp([]fingerMove{{0, -500}}, 0)
	units := 0
	for _, e := range out {
		units += e.units
	}
	if notches < 5 || units > -600 {
		t.Errorf("500 px at once: %d units, %d notches; want all of about 6 notches' worth", units, notches)
	}
	n, _ := heard(out)
	if len(n) != notches {
		t.Errorf("the scroller reckons %d notches, the units it sent make %d", notches, len(n))
	}
	for i := 1; i < len(n); i++ {
		if gap := n[i] - n[i-1]; gap < appNotchEvery {
			t.Errorf("notch %d came %v after the last, sooner than %v", i, gap, appNotchEvery)
		}
	}
}

func TestAppGain(t *testing.T) {
	for _, c := range []struct {
		rowH  int32
		speed float64
		want  float64
	}{{33, 0, 40.0 / 33}, {33, 2800, 40.0 / 33}, {33, 3080, 44.0 / 33}, {33, 20000, 52.0 / 33}, {20, 500, 2}, {0, 500, 1.2}} {
		if got := appGain(c.rowH, c.speed); math.Abs(got-c.want) > 1e-9 {
			t.Errorf("appGain(%d, %.0f) = %.3f, want %.3f", c.rowH, c.speed, got, c.want)
		}
	}
}

// refSwipes reads the wheel inputs of the reference app (a commercial
// remote-desktop program whose scrolling in terminals is smooth), recorded
// with tools/testing/wheelwatch while Claude Code was scrolled with it,
// split into swipes at pauses of 200 ms.
func refSwipes(t *testing.T) [][]wheelIn {
	f, err := os.Open("testdata/ref-wheel.tsv")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	var all [][]wheelIn
	var cur []wheelIn
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		p := strings.Split(sc.Text(), "\t")
		if len(p) != 2 {
			continue
		}
		us, _ := strconv.ParseInt(p[0], 10, 64)
		u, _ := strconv.Atoi(p[1])
		at := time.Duration(us) * time.Microsecond
		if len(cur) > 0 && at-cur[len(cur)-1].at >= 200*time.Millisecond {
			all = append(all, cur)
			cur = nil
		}
		cur = append(cur, wheelIn{at, u})
	}
	if len(cur) > 0 {
		all = append(all, cur)
	}
	return all
}

// refFinger undoes the reference app's rule: its amounts are the pixels the fingers moved
// since the last one, doubled from 20 px on and doubled again from 40 (no
// amounts between 21 and 39 or between 81 and 159 occur).
func refFinger(units int) float64 {
	a := math.Abs(float64(units))
	switch {
	case a > 100:
		a /= 4
	case a > 20:
		a /= 2
	}
	return math.Copysign(a, float64(units))
}

// TestAppWheelAgainstReference plays the fingers of every recorded swipe of the reference app into
// the scroller and compares what Claude Code would scroll (by its wheel
// rule) with what it scrolls for the reference app's own inputs.
func TestAppWheelAgainstReference(t *testing.T) {
	type res struct {
		px, dur             float64
		refN, ourN          int
		refRows, ourRows    float64
		ourLast, refLongest time.Duration
	}
	var fast, slow []res
	for _, s := range refSwipes(t) {
		t0 := s[0].at
		var in []wheelIn
		var moves []fingerMove
		px := 0.0
		for _, e := range s {
			in = append(in, wheelIn{e.at - t0, e.units})
			d := refFinger(e.units)
			moves = append(moves, fingerMove{e.at - t0, d})
			px += d
		}
		un, ur := heard(in)
		out, n, r := replayApp(moves, 0)
		rr := res{px: px, dur: float64((s[len(s)-1].at - t0).Milliseconds()), refN: len(un), ourN: n, refRows: ur, ourRows: r}
		if len(out) > 0 {
			rr.ourLast = out[len(out)-1].at
		}
		if math.Abs(px) < 60 {
			continue // a touch, not a swipe
		}
		if testing.Verbose() && os.Getenv("PALMDESK_SWIPES") != "" {
			t.Logf("%5.0f px in %4.0f ms: reference %2d notches %4.0f rows; here %2d notches %4.0f rows (until %v)", px, rr.dur, rr.refN, ur, n, r, rr.ourLast.Round(time.Millisecond))
		}
		if speed := math.Abs(px) / math.Max(rr.dur, 30) * 1000; speed >= 1500 {
			fast = append(fast, rr)
		} else {
			slow = append(slow, rr)
		}
		if rr.ourLast > time.Duration(rr.dur)*time.Millisecond+150*time.Millisecond {
			t.Errorf("a swipe of %.0f ms: wheel input until %v (it should stop soon after the fingers)", rr.dur, rr.ourLast)
		}
	}
	med := func(v []float64) float64 {
		if len(v) == 0 {
			return 0
		}
		sort.Float64s(v)
		return v[len(v)/2]
	}
	sum := func(name string, rs []res) (ref, our float64) {
		var px, dur, un, on, ur, or []float64
		for _, r := range rs {
			px = append(px, math.Abs(r.px))
			dur = append(dur, r.dur)
			un = append(un, float64(r.refN))
			on = append(on, float64(r.ourN))
			ur = append(ur, math.Abs(r.refRows))
			or = append(or, math.Abs(r.ourRows))
		}
		ref, our = med(ur), med(or)
		t.Logf("%s: %d swipes, median %.0f px in %.0f ms; reference: %.0f notches, %.0f rows; here: %.0f notches, %.0f rows", name, len(rs), med(px), med(dur), med(un), ref, med(on), our)
		return ref, our
	}
	fu, fo := sum("fast swipes", fast)
	su, so := sum("slow swipes", slow)
	if len(fast) < 20 || len(slow) < 5 {
		t.Fatalf("too few swipes in the recording: %d fast, %d slow", len(fast), len(slow))
	}
	if fo < fu*0.8 || fo > fu*1.25 {
		t.Errorf("a fast swipe scrolls %.0f rows here, %.0f with the reference app", fo, fu)
	}
	if so < su*0.6 || so > su*1.7 {
		t.Errorf("a slow swipe scrolls %.0f rows here, %.0f with the reference app", so, su)
	}
}

// TestAppWheelFit tries values for the units a pixel earns against the reference app's
// recording (set PALMDESK_FIT=1 and run with -v): for each, how the rows a
// fast swipe scrolls compare with the reference app's for the same fingers, and how long
// the wheel goes on after the fingers' last movement.
func TestAppWheelFit(t *testing.T) {
	if os.Getenv("PALMDESK_FIT") == "" {
		t.Skip("set PALMDESK_FIT=1")
	}
	fast0, most0 := appFast, appMost
	defer func() { appFast, appMost = fast0, most0 }()
	swipes := refSwipes(t)
	med := func(v []float64) float64 {
		sort.Float64s(v)
		return v[len(v)/2]
	}
	for _, c := range [][2]float64{{2000, 1}, {2800, 1.3}, {2800, 1.6}, {2800, 2}, {2000, 1.5}, {2000, 2}, {3500, 1.6}, {3500, 2}, {2000, 4}} {
		appFast, appMost = c[0], c[1]
		var ratio, dn, over, rowsRef, rowsOur, slowRatio []float64
		for _, s := range swipes {
			t0 := s[0].at
			var in []wheelIn
			var moves []fingerMove
			px := 0.0
			for _, e := range s {
				in = append(in, wheelIn{e.at - t0, e.units})
				d := refFinger(e.units)
				moves = append(moves, fingerMove{e.at - t0, d})
				px += d
			}
			dur := float64((s[len(s)-1].at - t0).Milliseconds())
			if math.Abs(px) < 60 {
				continue
			}
			un, ur := heard(in)
			out, n, r := replayApp(moves, 0)
			if math.Abs(ur) < 1 || len(out) == 0 {
				continue
			}
			if math.Abs(px)/math.Max(dur, 30)*1000 < 1500 {
				slowRatio = append(slowRatio, math.Abs(r)/math.Abs(ur))
				continue
			}
			ratio = append(ratio, math.Abs(r)/math.Abs(ur))
			dn = append(dn, float64(n-len(un)))
			over = append(over, float64(out[len(out)-1].at.Milliseconds())-dur)
			rowsRef = append(rowsRef, math.Abs(ur))
			rowsOur = append(rowsOur, math.Abs(r))
		}
		sort.Float64s(ratio)
		sort.Float64s(over)
		t.Logf("fast %.0f most %.1f: fast swipes rows here/reference median %.2f (quarter %.2f, three quarters %.2f), rows %.0f vs reference %.0f, notches %+.0f; wheel goes on %.0f ms after the fingers (longest %.0f); slow swipes rows here/reference %.2f",
			c[0], c[1], ratio[len(ratio)/2], ratio[len(ratio)/4], ratio[len(ratio)*3/4], med(rowsOur), med(rowsRef), med(dn), over[len(over)/2], over[len(over)-1], med(slowRatio))
	}
}
