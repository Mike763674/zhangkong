//go:build windows

package host

import "testing"

func TestStepsIn(t *testing.T) {
	text := "h265 aaaa\nbaseline bbbb\nh265 cccc\nh264 cccc\n\nnot a line at all\nh265\n"
	for _, c := range []struct {
		phone                    string
		noH265, noHigh, tookH265 bool
	}{
		{"aaaa", false, false, true}, // its answers took H.265: sessions start with it
		{"bbbb", false, true, false},
		{"cccc", true, false, true}, // took it, then could not decode it: H.264
		{"dddd", false, false, false},
	} {
		a, b, k := stepsIn(text, c.phone)
		if a != c.noH265 || b != c.noHigh || k != c.tookH265 {
			t.Errorf("%s: noH265 %v, noHigh %v, tookH265 %v", c.phone, a, b, k)
		}
	}
}
