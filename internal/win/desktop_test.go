//go:build windows

package win

import (
	"errors"
	"fmt"
	"math"
	"testing"
	"time"
)

// The pixels Explorer gave desktop icons here, 2026-12-06, read off the
// grid's cell (the cell less its margin): on the phone's unfolded screen at
// 175%, and at 200% (there the list was still at 175%, so its cells came in
// seven eighths of the screen's pixels: 117, 126 and 131 for sizes 72, 89
// and 96).
func TestIconPixels(t *testing.T) {
	for _, c := range []struct{ dpi, size, px int32 }{
		{168, 16, 28}, {168, 24, 42}, {168, 28, 49}, {168, 29, 51}, {168, 48, 84}, {168, 64, 112}, {168, 68, 119}, {168, 72, 126},
		{168, 73, 128}, {168, 74, 128}, {168, 76, 130}, {168, 80, 133}, {168, 88, 138}, {168, 96, 144}, {168, 112, 156},
		{168, 128, 166}, {168, 160, 189}, {168, 192, 210}, {168, 224, 233}, {168, 256, 256},
		{192, 16, 32}, {192, 32, 64}, {192, 48, 96}, {192, 64, 128}, {192, 72, 134}, {192, 89, 144}, {192, 96, 150},
		{144, 28, 42}, {144, 40, 60},
		{96, 48, 48}, {96, 128, 128}, {96, 200, 200}, {96, 256, 256},
	} {
		if got := iconPixels(c.size, c.dpi); got != c.px {
			t.Errorf("size %d at %d dpi: %d pixels, Explorer made it %d", c.size, c.dpi, got, c.px)
		}
	}
	// A list left at 175% on a screen now at 200%.
	stale := listSpace{168, 192}
	for size, px := range map[int32]int32{16: 28, 28: 49, 48: 84, 64: 112, 72: 117, 89: 126, 96: 131} {
		if got := stale.iconPx()(size); got != px {
			t.Errorf("size %d on a list at 175%% on a screen at 200%%: %d of its pixels, Explorer made it %d", size, got, px)
		}
	}
	if w := stale.toList(RECT{0, 0, 2200, 2904}); w != (RECT{0, 0, 1925, 2541}) {
		t.Errorf("the work area for that list: %v", w)
	}
	if got := stale.toScreen(201); got != 230 {
		t.Errorf("its cell of 201 on the screen: %d, the icons lay 230 apart", got)
	}
	for dpi := int32(96); dpi <= 480; dpi += 24 {
		last := int32(0)
		for size := int32(16); size <= 256; size++ {
			px := iconPixels(size, dpi)
			if px < last {
				t.Fatalf("at %d dpi size %d is %d pixels, smaller than the size before (%d)", dpi, size, px, last)
			}
			last = px
		}
	}
}

// explorer plays Explorer's desktop: the cell it gives icons of a size is
// the icon and a margin that stays the same (75 px at 175%, 65 px at 150%,
// as measured: 28 gives 124 and 107).
type explorer struct {
	space listSpace
	px    func(size, dpi int32) int32 // the icon's pixels on the screen
}

func (e explorer) cell(size int32) int32 {
	margin := math.Round(43 * float64(e.space.listDPI) / 96)
	return int32(math.Round(float64(e.px(size, e.space.screenDPI))*e.space.ratio()) + margin)
}

// bruteFit is the largest size at which n icons fit, each size tried.
func bruteFit(n int32, work RECT, maxSize int32, cell func(int32) int32) int32 {
	for s := maxSize; s >= minIcon; s-- {
		if c := cell(s); gridRoom(work, c, c) >= n {
			return s
		}
	}
	return 0
}

// The largest size at which the icons fit is found with one change of
// size, on a folding phone's two screens and an emulator's, with a desktop
// of 151 icons.
func TestLargestFit(t *testing.T) {
	at175, at150, at200 := listSpace{168, 168}, listSpace{144, 144}, listSpace{192, 192}
	for _, c := range []struct {
		name          string
		space         listSpace
		work          RECT // of the screen
		n, start, max int32
		want          int32
		changes       int // changes of size allowed
	}{
		{"unfolded", at175, RECT{0, 0, 2200, 2916}, 151, 28, 96, 71, 1},
		{"unfolded, turned", at175, RECT{0, 0, 3000, 2116}, 151, 28, 96, 67, 1},
		{"folded", at175, RECT{0, 0, 1100, 2216}, 151, 28, 96, 27, 1},
		{"folded, coming from unfolded", at175, RECT{0, 0, 1100, 2216}, 151, 71, 96, 27, 1},
		{"unfolded, coming from folded", at175, RECT{0, 0, 2200, 2916}, 151, 27, 96, 71, 1},
		{"folded at 150%", at150, RECT{0, 0, 1100, 2228}, 151, 27, 96, 38, 1},
		{"emulator", at150, RECT{0, 0, 1080, 2172}, 151, 28, 96, 36, 1},
		{"already there", at175, RECT{0, 0, 2200, 2916}, 151, 71, 96, 71, 0},
		{"unfolded at 200%", at200, RECT{0, 0, 2200, 2904}, 151, 28, 96, 57, 1},
		{"unfolded, the scaling changed to 200% under a list at 175%", listSpace{168, 192}, RECT{0, 0, 2200, 2904}, 151, 71, 96, 57, 1},
		{"unfolded, the scaling changed to 150% under a list at 175%", listSpace{168, 144}, RECT{0, 0, 2200, 2928}, 151, 71, 96, 96, 1},
		{"unfolded at 150%: sizes past 128 pixels", at150, RECT{0, 0, 2200, 2928}, 151, 71, 96, 96, 1},
		{"few icons: no larger than allowed", at175, RECT{0, 0, 2200, 2916}, 30, 28, 96, 96, 1},
		{"few icons, already at the largest", at175, RECT{0, 0, 2200, 2916}, 30, 96, 96, 96, 0},
		{"130 icons unfolded: past 128 pixels", at175, RECT{0, 0, 2200, 2916}, 130, 71, 96, 96, 1},
		{"140 icons unfolded: past 128 pixels", at175, RECT{0, 0, 2200, 2916}, 140, 71, 96, 81, 1},
		{"coming from a size larger than allowed", at175, RECT{0, 0, 2200, 2916}, 151, 256, 96, 71, 2},
		{"too many for the smallest", at175, RECT{0, 0, 1100, 2216}, 400, 28, 96, 0, 1},
	} {
		cell := explorer{c.space, iconPixels}.cell
		work := c.space.toList(c.work)
		if got := bruteFit(c.n, work, c.max, cell); got != c.want {
			t.Fatalf("%s: the test itself expects %d where trying each size gives %d", c.name, c.want, got)
		}
		at, changes := c.start, 0
		size, cx, cy := largestFit(c.n, work, c.start, c.max, c.space.iconPx(), func(s int32) (int32, int32) {
			if s != at {
				changes++
			}
			at = s
			return cell(s), cell(s)
		})
		if size != c.want {
			t.Errorf("%s: size %d, want %d", c.name, size, c.want)
		}
		if changes > c.changes {
			t.Errorf("%s: the size was changed %d times, %d allowed", c.name, changes, c.changes)
		}
		wantAt := c.want
		if wantAt == 0 {
			wantAt = minIcon
		}
		if at != wantAt || cx != cell(wantAt) || cy != cell(wantAt) {
			t.Errorf("%s: the icons were left at %d (cell said to be %dx%d), want %d (%d)", c.name, at, cx, cy, wantAt, cell(wantAt))
		}
	}
}

// Whatever Explorer's cells turn out to be (pixels rounded another way,
// sizes not squeezed, another scaling than the one assumed, none known),
// the size chosen is one at which the icons really fit, its icons at most
// a few pixels smaller than at the largest such (the same when nothing is
// assumed), and the search ends in a few steps.
func TestLargestFitWrongModel(t *testing.T) {
	linear := func(round func(float64) float64) func(size, dpi int32) int32 {
		return func(size, dpi int32) int32 { return int32(round(float64(size) * float64(dpi) / 96)) }
	}
	works := []RECT{{0, 0, 2200, 2916}, {0, 0, 3000, 2116}, {0, 0, 1100, 2216}, {0, 0, 1080, 2172}, {0, 0, 3840, 2088}}
	for _, real := range []struct {
		name string
		e    explorer
	}{
		{"as measured, 175%", explorer{listSpace{168, 168}, iconPixels}},
		{"as measured, 250%", explorer{listSpace{240, 240}, iconPixels}},
		{"as measured, a list at 175% on a screen at 200%", explorer{listSpace{168, 192}, iconPixels}},
		{"not squeezed, 175%", explorer{listSpace{168, 168}, linear(math.Round)}},
		{"not squeezed, rounded down, 175%", explorer{listSpace{168, 168}, linear(math.Floor)}},
		{"not squeezed, rounded up, 150%", explorer{listSpace{144, 144}, linear(math.Ceil)}},
		{"one pixel more from size 50 on, 175%", explorer{listSpace{168, 168}, func(size, dpi int32) int32 { return iconPixels(size, dpi) + min(max(size-49, 0), 1) }}},
	} {
		for _, assumed := range []listSpace{{168, 168}, {96, 96}, {288, 288}, {168, 192}, {192, 168}, {}} {
			for _, screen := range works {
				work := real.e.space.toList(screen)
				for _, n := range []int32{1, 12, 60, 130, 151, 152, 153, 154, 155, 300, 1000} {
					for _, start := range []int32{16, 28, 48, 72, 96} {
						best := bruteFit(n, work, 96, real.e.cell)
						at, steps := int32(-1), 0
						size, cx, _ := largestFit(n, work, start, 96, assumed.iconPx(), func(s int32) (int32, int32) {
							steps++
							at = s
							return real.e.cell(s), real.e.cell(s)
						})
						what := fmt.Sprintf("%s, assumed %v: %d icons from size %d on %v", real.name, assumed, n, start, work)
						if steps > 12 {
							t.Fatalf("%s: %d steps", what, steps)
						}
						if best == 0 {
							if size != 0 || at != minIcon {
								t.Fatalf("%s: they fit at no size, got %d (icons left at %d)", what, size, at)
							}
							continue
						}
						if size != at || cx != real.e.cell(size) || gridRoom(work, cx, cx) < n {
							t.Fatalf("%s: size %d (icons left at %d, cell %d) does not hold them", what, size, at, cx)
						}
						if short := real.e.cell(best) - cx; size > best || short > 4 || (assumed.iconPx() == nil && size != best) {
							t.Fatalf("%s: size %d (cell %d), the largest that fits is %d (cell %d)", what, size, cx, best, real.e.cell(best))
						}
					}
				}
			}
		}
	}
}

// The grid is spread so that its columns and rows fill the work area, and
// holds as many icons as before.
func TestSpreadGrid(t *testing.T) {
	for _, c := range []struct {
		work           RECT
		cx, cy, sx, sy int32
	}{
		{RECT{0, 0, 2200, 2916}, 199, 199, 200, 208}, // 11 columns, 14 rows
		{RECT{0, 0, 1100, 2216}, 122, 122, 122, 123}, // 9 columns, 18 rows
		{RECT{0, 0, 2200, 2916}, 219, 219, 220, 224}, // 10 columns, 13 rows
		{RECT{0, 0, 100, 100}, 243, 243, 243, 243},   // no room for one: left alone
	} {
		sx, sy := spreadGrid(c.work, c.cx, c.cy)
		if sx != c.sx || sy != c.sy {
			t.Errorf("%dx%d on %dx%d: spread to %dx%d, want %dx%d", c.cx, c.cy, c.work.W(), c.work.H(), sx, sy, c.sx, c.sy)
		}
		if gridRoom(c.work, sx, sy) != gridRoom(c.work, c.cx, c.cy) {
			t.Errorf("%dx%d on %dx%d: the spread grid holds %d icons, not %d", c.cx, c.cy, c.work.W(), c.work.H(), gridRoom(c.work, sx, sy), gridRoom(c.work, c.cx, c.cy))
		}
	}
	for w := int32(300); w < 4000; w += 7 {
		for c := int32(20); c < 400; c += 3 {
			work := RECT{0, 0, w, w + 311}
			sx, sy := spreadGrid(work, c, c)
			if sx < c || sy < c || gridRoom(work, sx, sy) != gridRoom(work, c, c) {
				t.Fatalf("%d on %dx%d: spread to %dx%d", c, work.W(), work.H(), sx, sy)
			}
		}
	}
}

// enumFake plays an IEnumIDList: it hands out items in order, as many at a
// call as asked for (S_FALSE with fewer: the last), fails when asked for
// more than most (0: any), and fails the call failAt (counted from 1).
type enumFake struct {
	items  []uintptr
	at     int
	most   int
	failAt int
	asked  []int
	buf    []uintptr
}

func (e *enumFake) next(want int) (int, uintptr) {
	const sFalse, eInvalidArg, eFail = 1, 0x80070057, 0x80004005
	e.asked = append(e.asked, want)
	if len(e.asked) == e.failAt {
		return 0, eFail
	}
	if e.most > 0 && want > e.most {
		return 0, eInvalidArg
	}
	got := copy(e.buf[:want], e.items[e.at:])
	e.at += got
	if got < want {
		return got, sFalse
	}
	return got, 0
}

func items(n int) []uintptr {
	v := make([]uintptr, n)
	for i := range v {
		v[i] = uintptr(i + 1)
	}
	return v
}

// Icons come iconBatch at a time, the last short batch (S_FALSE) with
// them; an enumerator that hands out one at a time is asked for one at a
// time; one that fails midway leaves what came before it.
func TestBatches(t *testing.T) {
	for _, c := range []struct {
		name  string
		e     enumFake
		got   int   // items handed to fn, 1.. in order
		asked []int // what each call asked for
	}{
		{"130 icons", enumFake{items: items(130)}, 130, []int{64, 64, 64}},
		{"128 icons: the third call brings none", enumFake{items: items(128)}, 128, []int{64, 64, 64}},
		{"3 icons", enumFake{items: items(3)}, 3, []int{64}},
		{"none", enumFake{}, 0, []int{64}},
		{"one at a time only", enumFake{items: items(3), most: 1}, 3, []int{64, 1, 1, 1, 1}},
		{"failing after a batch", enumFake{items: items(100), failAt: 2}, 64, []int{64, 64}},
		{"failing at once, then one at a time", enumFake{items: items(2), failAt: 1}, 2, []int{64, 1, 1, 1}},
	} {
		c.e.buf = make([]uintptr, iconBatch)
		var got []uintptr
		batches(c.e.buf, c.e.next, func(it uintptr) { got = append(got, it) })
		if len(got) != c.got {
			t.Errorf("%s: %d items, want %d", c.name, len(got), c.got)
		}
		for i, it := range got {
			if it != uintptr(i+1) {
				t.Errorf("%s: item %d is %d", c.name, i, it)
				break
			}
		}
		if fmt.Sprint(c.e.asked) != fmt.Sprint(c.asked) {
			t.Errorf("%s: asked for %v, want %v", c.name, c.e.asked, c.asked)
		}
	}

	// Empty slots are passed over, and a count larger than asked for is
	// held to the buffer.
	buf := make([]uintptr, 4)
	calls, n := 0, 0
	batches(buf, func(want int) (int, uintptr) {
		calls++
		copy(buf, []uintptr{5, 0, 7, 9})
		return 99, 1
	}, func(it uintptr) {
		if it == 0 {
			t.Error("an empty slot was handed out")
		}
		n++
	})
	if calls != 1 || n != 3 {
		t.Errorf("an overcounting enumerator: %d calls, %d items, want 1 and 3", calls, n)
	}
}

// Where icons lie: outside the work area by more than a quarter of a cell,
// on another's spot, how far apart and how far they reach.
func TestIconSpots(t *testing.T) {
	work := RECT{0, 0, 1000, 800}
	pts := []POINT{{0, 0}, {920, 0}, {950, 0}, {-1, 0}, {0, 0}, {0, 720}, {0, 750}}
	out, shared := iconStats(pts, work, 100, 100)
	if out != 3 || shared != 1 {
		t.Errorf("iconStats: %d outside, %d sharing, want 3 and 1", out, shared)
	}
	if out, shared := iconStats(nil, work, 100, 100); out != 0 || shared != 0 {
		t.Errorf("iconStats of none: %d, %d", out, shared)
	}

	grid := []POINT{{10, 20}, {110, 20}, {230, 20}, {10, 140}, {110, 140}}
	if dx, dy := iconSteps(grid); dx != 100 || dy != 120 {
		t.Errorf("iconSteps: %dx%d, want 100x120", dx, dy)
	}
	if dx, dy := iconSteps(grid[:1]); dx != 0 || dy != 0 {
		t.Errorf("iconSteps of one icon: %dx%d", dx, dy)
	}
	if right, bottom := iconExtent(grid, 100, 90); right != 330 || bottom != 230 {
		t.Errorf("iconExtent: %d,%d, want 330,230", right, bottom)
	}
	if right, bottom := iconExtent(nil, 100, 90); right != 0 || bottom != 0 {
		t.Errorf("iconExtent of none: %d,%d", right, bottom)
	}
}

// Restore tries again while Explorer is only busy: not when it is done, nor
// for another error, nor more than tries times, nor when Explorer does not
// take messages again after the pause (it has just stopped responding, and
// a try would wait on it for good); it asks whether it does only before a
// try that would follow, after the pause.
func TestRetrySlow(t *testing.T) {
	slow := fmt.Errorf("the desktop's icons did not answer within %d ms: %w", listWait, errListSlow)
	other := errors.New("no shell view")
	for _, c := range []struct {
		name                 string
		errs                 []error // what each try returns
		silentAt             int     // the probe from which Explorer does not answer (0: it always does)
		tries, waits, probes int
		last                 error
	}{
		{"done at once", []error{nil}, 0, 1, 0, 0, nil},
		{"busy, then done", []error{slow, slow, nil}, 0, 3, 2, 2, nil},
		{"busy throughout", []error{slow, slow, slow, nil}, 0, 3, 2, 2, slow},
		{"another error", []error{other, nil}, 0, 1, 0, 0, other},
		{"busy, then another error", []error{slow, other, nil}, 0, 2, 1, 1, other},
		{"busy, then not answering", []error{slow, nil}, 1, 1, 1, 1, errListHung},
		{"busy twice, then not answering", []error{slow, slow, nil}, 2, 2, 2, 2, errListHung},
		{"busy at the last try: not asked", []error{slow, slow, slow}, 3, 3, 2, 2, slow},
	} {
		tries, waits, probes := 0, 0, 0
		err := retrySlow(3, time.Second, func() error {
			tries++
			if probes != waits {
				t.Errorf("%s: try %d without asking whether Explorer answers after the pause", c.name, tries)
			}
			return c.errs[tries-1]
		}, func() bool {
			probes++
			if probes != waits {
				t.Errorf("%s: asked whether Explorer answers before the pause", c.name)
			}
			return c.silentAt == 0 || probes < c.silentAt
		}, func(d time.Duration) {
			if d != time.Second {
				t.Errorf("%s: waited %v", c.name, d)
			}
			waits++
		})
		if tries != c.tries || waits != c.waits || probes != c.probes || err != c.last {
			t.Errorf("%s: %d tries, %d waits, %d probes, %v; want %d, %d, %d, %v", c.name, tries, waits, probes, err, c.tries, c.waits, c.probes, c.last)
		}
	}
}

// A call into Explorer that came back failed (a step of putting the icons
// back that it turned down) is an error with what it was for and its code,
// so that the layout is kept for another try; one that came back done,
// S_FALSE too, is none. What lies above an HRESULT's 32 bits does not
// count.
func TestFailed(t *testing.T) {
	const rpcECallRejected, eFail, sFalse = 0x80010001, 0x80004005, 1
	for _, c := range []struct {
		what string
		hr   uintptr
		want string // "": no error
	}{
		{"icon size", rpcECallRejected, "icon size: 0x80010001"},
		{"folder flags", eFail, "folder flags: 0x80004005"},
		{"placing icons", 0xFFFFFFFF_00000000 | eFail, "placing icons: 0x80004005"},
		{"icon size", 0, ""},
		{"icon size", sFalse, ""},
		{"icon size", 0xFFFFFFFF_00000000, ""},
	} {
		err := failed(c.what, c.hr)
		if (err == nil) != (c.want == "") || err != nil && err.Error() != c.want {
			t.Errorf("failed(%q, 0x%x) = %v, want %q", c.what, c.hr, err, c.want)
		}
	}
}

// Icons are placed once Explorer's count of the desktop's items has stayed
// the same, near what the layout has places for: not while it is still
// listing them (a pause on the way included), nor on a count it could not
// read, nor on none listed yet, however few icons the layout has; with
// icons deleted since, at a count a little lower; and when it never comes
// near, after the reads allowed.
func TestSettleItems(t *testing.T) {
	const unread = -1
	for _, c := range []struct {
		name    string
		want    int32
		counts  []int32 // what each read gives (the last one from then on)
		settled bool
		reads   int
	}{
		{"listed already", 151, []int32{151}, true, 2},
		{"still listing", 151, []int32{0, 40, 120, 151}, true, 5},
		{"a pause on the way", 151, []int32{40, 40, 40, 151}, true, 5},
		{"not read at first", 151, []int32{unread, unread, 151}, true, 4},
		{"a few deleted since", 151, []int32{140}, true, 2},
		{"more than saved", 151, []int32{160}, true, 2},
		{"two of a few deleted", 10, []int32{8}, true, 2},
		{"one icon, none listed yet", 1, []int32{0, 0, 1}, true, 4},
		{"two icons, none listed yet", 2, []int32{0, 0, 0, 2}, true, 5},
		{"two icons, one deleted", 2, []int32{1}, true, 2},
		{"three icons, none listed yet", 3, []int32{0, 0, 3}, true, 4},
		{"one icon, deleted: never near", 1, []int32{0}, false, 14},
		{"many deleted: never near", 151, []int32{50}, false, 14},
		{"never read", 151, []int32{unread}, false, 14},
		{"still rising at the end", 151, []int32{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 151}, false, 14},
	} {
		reads, sleeps := 0, 0
		got := settleItems(c.want, 14, 300*time.Millisecond, func() int32 {
			n := c.counts[min(reads, len(c.counts)-1)]
			reads++
			return n
		}, func(d time.Duration) {
			if d != 300*time.Millisecond {
				t.Errorf("%s: waited %v", c.name, d)
			}
			sleeps++
		})
		if got != c.settled || reads != c.reads || sleeps != reads-1 {
			t.Errorf("%s: settled %v after %d reads, %d waits; want %v after %d", c.name, got, reads, sleeps, c.settled, c.reads)
		}
	}
	for _, c := range []struct {
		n, want int32
		near    bool
	}{
		{151, 151, true}, {136, 151, true}, {135, 151, false}, {300, 151, true},
		{8, 10, true}, {7, 10, false}, {1, 3, true}, {0, 3, false},
		{1, 2, true}, {0, 2, false}, {1, 1, true}, {0, 1, false},
	} {
		if itemsNear(c.n, c.want) != c.near {
			t.Errorf("itemsNear(%d, %d) = %v", c.n, c.want, !c.near)
		}
	}
}
