//go:build windows

package host

import (
	"bytes"
	"testing"
	"time"

	"github.com/pion/rtp"

	"palmdesk/internal/capture"
)

// How the sound track's packets are numbered: on across runs, and with
// timestamps that move on over a pause, in whole packets.
func TestAudioLine(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	ms := func(n int) time.Time { return t0.Add(time.Duration(n) * time.Millisecond) }
	var l audioLine
	for _, c := range []struct {
		why   string
		at    time.Time
		step  uint32
		first bool
		seq   uint16
		ts    uint32
		mark  bool
	}{
		{"the first packet", ms(0), 0, true, 1, 960, true},
		{"the next, on time", ms(20), 960, false, 2, 1920, false},
		{"15 ms late", ms(55), 960, false, 3, 2880, false},
		{"15 ms early", ms(60), 960, false, 4, 3840, false},
		{"90 ms late, as the first of a burst from FFmpeg can be", ms(170), 960, false, 5, 4800, false},
		{"150 ms late: not yet a pause", ms(340), 960, false, 6, 5760, false},
		{"after half a second of silence", ms(840), 960, false, 7, 5760 + 500*48, true},
		{"on time again", ms(860), 960, false, 8, 29760 + 960, false},
		{"175 ms late: whole packets", ms(1055), 960, false, 9, 30720 + 960 + 8*960, true},
		{"after two packets dropped on the way here", ms(1115), 3 * 960, false, 10, 39360 + 3*960, false},
		{"a new run, 2 s after the last packet", ms(3115), 0, true, 11, 42240 + 2000*48, true},
		{"its second packet", ms(3135), 960, false, 12, 138240 + 960, false},
		{"a new run three hours on: an hour's worth", ms(3135 + 3*3600_000), 0, true, 13, 139200 + 960 + 3600_000*48, true},
		{"a new run at once", ms(3135 + 3*3600_000 + 30), 0, true, 14, 172940160 + 960, true},
	} {
		seq, ts, mark := l.next(c.at, c.step, c.first)
		if seq != c.seq || ts != c.ts || mark != c.mark {
			t.Errorf("%s: seq %d, ts %d, mark %v; want %d, %d, %v", c.why, seq, ts, mark, c.seq, c.ts, c.mark)
		}
	}

	// Both wrap around.
	l = audioLine{seq: 65535, ts: 1<<32 - 480, at: t0}
	if seq, ts, mark := l.next(ms(20), 960, false); seq != 0 || ts != 480 || mark {
		t.Errorf("wrapping: seq %d, ts %d, mark %v", seq, ts, mark)
	}
}

// Sound that plays on comes from FFmpeg in bursts (see audioJitter): 4 or 5
// packets at once, 80 to 110 ms after the burst before, and on a busy PC one
// now and then 20 ms later still, the next as much sooner. None of that is
// a pause: the timestamps go on one packet at a time, without a marker. A
// pause after it is one.
func TestAudioLineBursts(t *testing.T) {
	gaps := []time.Duration{80, 90, 100, 110} // ms after the burst before
	sizes := []int{4, 5, 5, 5}                // its packets: 380 ms of sound every 380 ms
	var l audioLine
	at := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	var seq uint16
	var ts uint32
	for b := range 400 { // 38 s
		if b > 0 {
			at = at.Add(gaps[b%4] * time.Millisecond)
			switch b % 10 {
			case 3:
				at = at.Add(20 * time.Millisecond)
			case 4:
				at = at.Add(-20 * time.Millisecond)
			}
		}
		for i := range sizes[b%4] {
			first := b == 0 && i == 0
			s, tt, mark := l.next(at.Add(time.Duration(i)*300*time.Microsecond), 960, first)
			if !first && (mark || s != seq+1 || tt != ts+960) {
				t.Fatalf("burst %d, packet %d: seq %d, ts %d, mark %v after seq %d, ts %d", b, i, s, tt, mark, seq, ts)
			}
			seq, ts = s, tt
		}
	}
	if s, tt, mark := l.next(l.at.Add(time.Second), 960, false); s != seq+1 || tt != ts+48_000 || !mark {
		t.Errorf("after a second of silence: seq %d, ts %d, mark %v; want %d, %d, true", s, tt, mark, seq+1, ts+48_000)
	}
}

type rtpRecorder []*rtp.Packet

func (r *rtpRecorder) WriteRTP(p *rtp.Packet) error {
	*r = append(*r, p.Clone())
	return nil
}

// What goes out of what the encoder gives: its Opus packets, numbered on
// from the run before; nothing else.
func TestSendAudio(t *testing.T) {
	t0 := time.Date(2026, 12, 7, 20, 0, 0, 0, time.UTC)
	payload := []byte{0xfc, 0xff, 0xfe}
	opus := func(seq uint16, ts uint32, after time.Duration) capture.Packet {
		b, err := (&rtp.Packet{Header: rtp.Header{Version: 2, Marker: true, PayloadType: capture.AudioPayloadType, SequenceNumber: seq, Timestamp: ts, SSRC: 0xcafebabe}, Payload: payload}).Marshal()
		if err != nil {
			t.Fatal(err)
		}
		return capture.Packet{Data: b, At: t0.Add(after)}
	}
	// An RTCP sender report like FFmpeg's (it would read as an RTP packet,
	// payload type 72, timestamp 0xcafebabe).
	sr := capture.Packet{At: t0, Data: []byte{0x80, 200, 0, 6, 0xca, 0xfe, 0xba, 0xbe,
		0xe9, 0x3c, 0x5a, 0x10, 0x80, 0, 0, 0, 0x12, 0x34, 0x56, 0x78, 0, 0, 0, 0, 0, 0, 0, 0}}
	const start = 0x7000_0000 // the encoder's own first timestamp
	in := make(chan capture.Packet, 8)
	in <- sr
	in <- opus(4000, start, 0)
	in <- opus(4001, start+960, 20*time.Millisecond)
	// One cut short, and the next after a second of silence.
	in <- capture.Packet{At: t0.Add(30 * time.Millisecond), Data: []byte{0x80, 0x80 | capture.AudioPayloadType, 0}}
	in <- opus(4002, start+1920, 1040*time.Millisecond)
	close(in)

	// The run before sent its last packet 3 s earlier.
	s := &Session{aLine: audioLine{seq: 100, ts: 5000, at: t0.Add(-3 * time.Second)}}
	var out rtpRecorder
	firsts := 0
	first := func() {
		if len(out) != 0 {
			t.Errorf("told of the first packet after %d went out", len(out))
		}
		firsts++
	}
	if n := s.sendAudio(in, &out, first); n != 3 || len(out) != 3 || s.aPackets.Load() != 3 {
		t.Fatalf("%d packets said, %d written, %d counted; want 3", n, len(out), s.aPackets.Load())
	}
	if firsts != 1 {
		t.Errorf("told of the first packet %d times", firsts)
	}
	for i, want := range []struct {
		seq  uint16
		ts   uint32
		mark bool
	}{
		{101, 5000 + 3000*48, true},
		{102, 149000 + 960, false},
		{103, 149960 + 960 + 1000*48, true},
	} {
		p := out[i]
		if p.SequenceNumber != want.seq || p.Timestamp != want.ts || p.Marker != want.mark {
			t.Errorf("packet %d: seq %d, ts %d, marker %v; want %d, %d, %v", i, p.SequenceNumber, p.Timestamp, p.Marker, want.seq, want.ts, want.mark)
		}
		if p.PayloadType != capture.AudioPayloadType || !bytes.Equal(p.Payload, payload) {
			t.Errorf("packet %d: payload type %d, payload %x", i, p.PayloadType, p.Payload)
		}
	}
	if s.aLine.seq != 103 || s.aLine.ts != 198920 || !s.aLine.at.Equal(t0.Add(1040*time.Millisecond)) {
		t.Errorf("the line ends at %+v", s.aLine)
	}
}
