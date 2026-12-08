package capture

import "testing"

func TestStartsKeyframeH265(t *testing.T) {
	for _, c := range []struct {
		name string
		p    []byte
		want bool
	}{
		{"IDR_W_RADL", []byte{19 << 1, 1, 0xaa}, true},
		{"CRA", []byte{21 << 1, 1, 0xaa}, true},
		{"TRAIL_R", []byte{1 << 1, 1, 0xaa}, false},
		{"VPS", []byte{32 << 1, 1, 0xaa}, true},
		{"PPS", []byte{34 << 1, 1, 0xaa}, false},
		{"AP with VPS", []byte{48 << 1, 1, 0, 3, 32 << 1, 1, 0xaa}, true},
		{"AP of trailing slices", []byte{48 << 1, 1, 0, 3, 1 << 1, 1, 0xaa, 0, 3, 1 << 1, 1, 0xbb}, false},
		{"FU start of IDR", []byte{49 << 1, 1, 0x80 | 19, 0xaa}, true},
		{"FU middle of IDR", []byte{49 << 1, 1, 19, 0xaa}, false},
		{"FU start of TRAIL", []byte{49 << 1, 1, 0x80 | 1, 0xaa}, false},
		{"short", []byte{19 << 1}, false},
	} {
		if got := KeyframeStart(CodecH265, c.p); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
	// H.264 goes as before.
	if !KeyframeStart(CodecH264, []byte{0x65, 0x88}) || KeyframeStart(CodecH264, []byte{0x41, 0x9a}) {
		t.Error("H.264 IDR/non-IDR")
	}
}
