//go:build windows

package capture

import (
	"strings"
	"testing"
)

// What FFmpeg is asked to do for the sound.
func TestAudioArgs(t *testing.T) {
	a := strings.Join(audioArgs("f32le", 44100, 2, 96_000, 5006), " ")
	for _, want := range []string{
		"-f f32le -ar 44100 -ac 2 -i pipe:0",
		"-c:a libopus -b:a 96000 -application lowdelay -frame_duration 20 -ar 48000 -ac 2",
		// No RTCP: its reports would come to the port the Opus packets do.
		"-f rtp -rtpflags skip_rtcp -payload_type 111 ",
	} {
		if !strings.Contains(a, want) {
			t.Errorf("%q is missing in\n%s", want, a)
		}
	}
	if !strings.HasSuffix(a, " udp://127.0.0.1:5006?pkt_size=1200") {
		t.Errorf("not sent to the socket:\n%s", a)
	}
}

func TestIsAudioRTP(t *testing.T) {
	opus := []byte{0x80, 0x80 | AudioPayloadType, 0x12, 0x34, 0, 0, 3, 0xc0, 0xca, 0xfe, 0xba, 0xbe, 0xfc, 0xff, 0xfe}
	// What FFmpeg's RTP muxer sends ahead of the first packet without
	// skip_rtcp: a sender report of 28 bytes (a parser that does not look
	// takes it for RTP with the marker set, payload type 72).
	sr := []byte{0x80, 200, 0, 6, 0xca, 0xfe, 0xba, 0xbe,
		0xe9, 0x3c, 0x5a, 0x10, 0x80, 0, 0, 0, // NTP time
		0x12, 0x34, 0x56, 0x78, // RTP time
		0, 0, 0, 0, 0, 0, 0, 0} // packets and bytes
	for _, c := range []struct {
		name string
		b    []byte
		want bool
	}{
		{"Opus", opus, true},
		{"Opus without the marker", append([]byte{0x80, AudioPayloadType}, opus[2:]...), true},
		{"just the header", opus[:12], true},
		{"sender report", sr, false},
		{"receiver report", append([]byte{0x81, 201, 0, 7}, make([]byte, 28)...), false},
		{"video", append([]byte{0x80, PayloadType}, opus[2:]...), false},
		{"version 1", append([]byte{0x40, opus[1]}, opus[2:]...), false},
		{"short", opus[:11], false},
		{"empty", nil, false},
	} {
		if got := isAudioRTP(c.b); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
