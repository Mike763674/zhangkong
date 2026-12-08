//go:build windows

package win

import "testing"

// The step SetScale sets: relative to the recommended scaling, rounded down
// to one of dpiSteps and kept within what Windows allows. setScale compares
// it with the step the output has, and sets nothing when they are the same.
func TestScaleStep(t *testing.T) {
	// Recommended 150% (index 2), 100% to 250% allowed.
	const lo, hi = -2, 4
	for _, c := range []struct {
		percent, applied int
		rel              int32
	}{
		{150, 150, 0},
		{175, 175, 1},
		{180, 175, 1}, // rounded down to a step
		{100, 100, -2},
		{90, 100, -2}, // below the lowest step
		{250, 250, 4},
		{500, 250, 4}, // more than Windows allows here
	} {
		rel, applied := scaleStep(c.percent, lo, hi)
		if rel != c.rel || applied != c.applied {
			t.Errorf("%d%%: step %d (%d%%), want %d (%d%%)", c.percent, rel, applied, c.rel, c.applied)
		}
	}
}
