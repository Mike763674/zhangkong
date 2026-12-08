//go:build windows

package win

import "testing"

// The capture ends when another device has become the default output, and
// only then: not while either id is unknown.
func TestOutputChanged(t *testing.T) {
	const speakers, headphones = "{0.0.0.00000000}.{speakers}", "{0.0.0.00000000}.{headphones}"
	for _, c := range []struct {
		opened, now string
		want        bool
	}{
		{speakers, speakers, false},
		{speakers, headphones, true},
		{speakers, "", false}, // no default output, or it could not be read
		{"", headphones, false},
		{"", "", false},
	} {
		if got := outputChanged(c.opened, c.now); got != c.want {
			t.Errorf("opened on %q, default now %q: changed %v", c.opened, c.now, got)
		}
	}
}
