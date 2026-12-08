//go:build windows

package win

import "testing"

// The Go runtime has 2000 slots for Windows callbacks and never frees one.
// Monitors and TopWindows used to make a new callback on every call, which
// ended the host ("fatal error: too many callback functions") once it had
// run long enough. Both only read (monitors, windows), so they can be called
// freely here.
func TestEnumerationsKeepOneCallback(t *testing.T) {
	var mons, wins int
	for i := 0; i < 2600; i++ {
		mons = len(Monitors())
		if i%2 == 0 {
			wins = len(TopWindows())
		}
	}
	if mons == 0 {
		t.Error("no monitor found")
	}
	t.Logf("%d monitor(s), %d window(s), 3900 enumerations", mons, wins)
}

func TestDXGIOutputOfPrimary(t *testing.T) {
	for _, m := range Monitors() {
		a, o, ok := DXGIOutputOf(m.Handle)
		t.Logf("%s %v: adapter %d output %d found=%v", m.Device, m.Rect, a, o, ok)
		if m.Primary && !ok {
			t.Errorf("the primary monitor %s is not among the adapters' outputs", m.Device)
		}
	}
	if _, _, ok := DXGIOutputOf(0); ok {
		t.Error("found a monitor with a zero handle")
	}
}

func TestUseModeKeepsWhatIsUsedInFront(t *testing.T) {
	v := &VirtualDisplay{modes: [][2]int{{1000, 2200}, {2200, 1000}, {1100, 2300}, {2300, 1100}, {3840, 2160}, {1920, 1080}}}
	v.useMode(1100, 2300)
	v.trimModes()
	want := [][2]int{{1100, 2300}, {2300, 1100}, {1000, 2200}, {2200, 1000}, {3840, 2160}, {1920, 1080}}
	if len(v.modes) != len(want) {
		t.Fatalf("modes %v, want %v", v.modes, want)
	}
	for i := range want {
		if v.modes[i] != want[i] {
			t.Fatalf("modes %v, want %v", v.modes, want)
		}
	}
	// A full list drops from its end: the sizes used last stay.
	v.modes = nil
	for i := 0; i < maxModes+6; i++ {
		v.modes = append(v.modes, [2]int{1000 + i, 2000})
	}
	last := [2]int{1000 + maxModes + 5, 2000}
	v.useMode(last[0], last[1])
	v.trimModes()
	if len(v.modes) != maxModes || v.modes[0] != last {
		t.Fatalf("after trimming: %d modes, first %v", len(v.modes), v.modes[0])
	}
}
