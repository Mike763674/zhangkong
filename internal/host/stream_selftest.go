//go:build windows

package host

import (
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"

	"palmdesk/internal/capture"
	"palmdesk/internal/win"
)

// StreamSelfTest runs the video stream on a monitor through what a session
// does — hold the picture while connecting, go live, swap encoders, pause
// for the background and come back, take over a standby encoder — and
// checks what a phone would get: every start is a keyframe, sequence numbers
// run on without a gap, timestamps never go back. Nothing is sent anywhere.
func StreamSelfTest(cfg Config, mon uintptr, logf func(string, ...any)) error {
	start := func(kind encKind) (*capture.Encoder, error) {
		o := EncoderOptions(cfg, mon)
		o.Bitrate = 6_000_000
		if kind == kindStandby {
			o.KeyEvery = standbyKeyEvery
		}
		return capture.Start(o)
	}
	type sent struct {
		seq    uint16
		ts     uint32
		key    bool
		marker bool
		at     time.Time
	}
	var mu sync.Mutex
	var out []sent
	newStream := func() *stream {
		return &stream{t0: time.Now(), start: start, logf: logf, tap: func(p *rtp.Packet) {
			mu.Lock()
			out = append(out, sent{p.SequenceNumber, p.Timestamp, capture.StartsKeyframe(p.Payload), p.Marker, time.Now()})
			mu.Unlock()
		}}
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(out)
	}
	// check looks at everything sent from index from on.
	check := func(step string, from int, liveAt time.Time, keyFirst bool) error {
		mu.Lock()
		defer mu.Unlock()
		if len(out) <= from+1 {
			return fmt.Errorf("%s: nothing sent", step)
		}
		if keyFirst && !out[from].key {
			return fmt.Errorf("%s: the first packet is not a keyframe", step)
		}
		for i := max(from, 1); i < len(out); i++ {
			if out[i].seq != out[i-1].seq+1 {
				return fmt.Errorf("%s: sequence jumps from %d to %d", step, out[i-1].seq, out[i].seq)
			}
			if int32(out[i].ts-out[i-1].ts) < 0 {
				return fmt.Errorf("%s: timestamp goes back at packet %d", step, i)
			}
		}
		frames, keys := 0, 0
		var gap time.Duration
		for i := from; i < len(out); i++ {
			if out[i].marker {
				frames++
			}
			if out[i].key && (i == from || out[i-1].ts != out[i].ts) {
				keys++
			}
			if i > from {
				gap = max(gap, out[i].at.Sub(out[i-1].at))
			}
		}
		if keys == 0 {
			return fmt.Errorf("%s: no keyframe", step)
		}
		logf("%s: first packet %v after the change, %d frames, %d keyframes, longest pause %v", step, out[from].at.Sub(liveAt).Round(time.Millisecond), frames, keys, gap.Round(time.Millisecond))
		return nil
	}

	// 1. A phone connecting: the encoder starts at once, the picture is
	// held, and sent the moment the connection is up.
	st := newStream()
	st.run(kindNormal)
	time.Sleep(700 * time.Millisecond)
	if n := count(); n != 0 {
		return fmt.Errorf("connecting: %d packets sent before going live", n)
	}
	live := time.Now()
	st.goLive()
	time.Sleep(600 * time.Millisecond)
	if err := check("connect", 0, live, true); err != nil {
		return err
	}

	// 2. A keyframe on request: a new encoder takes over without a gap.
	n := count()
	t := time.Now()
	st.restart()
	time.Sleep(1200 * time.Millisecond)
	if err := check("swap", n-1, t, false); err != nil {
		return err
	}

	// 3. The app goes to the background and comes back.
	st.hold(kindStandby)
	time.Sleep(50 * time.Millisecond)
	n = count()
	time.Sleep(1500 * time.Millisecond)
	if m := count(); m != n {
		return fmt.Errorf("background: %d packets sent while held", m-n)
	}
	live = time.Now()
	st.goLive()
	time.Sleep(1200 * time.Millisecond)
	if err := check("back in front", n, live, true); err != nil {
		return err
	}
	st.stop()

	// 4. A phone coming back to the standby encoder its last session left.
	enc, err := start(kindStandby)
	if err != nil {
		return err
	}
	sb := &standby{enc: enc, mon: mon, timer: time.NewTimer(time.Hour)}
	go sb.read()
	time.Sleep(1500 * time.Millisecond)
	mu.Lock()
	out = nil
	mu.Unlock()
	st = newStream()
	if !st.adopt(sb) {
		sb.stop()
		return fmt.Errorf("standby: not taken over")
	}
	st.run(kindNormal)
	live = time.Now()
	st.goLive()
	time.Sleep(1200 * time.Millisecond)
	err = check("standby", 0, live, true)
	st.stop()
	return err
}

// BurstSelfTest measures how big the encoder's pictures are the local
// network's way and the internet's (capture.Options.Steady): H.265 at the
// given ceiling on a monitor, a key frame twice a second for three seconds
// (the screen is composed again every 100 ms so that frames come). Nothing
// is sent anywhere.
func BurstSelfTest(cfg Config, mon win.Monitor, bitrate int, logf func(string, ...any)) error {
	for _, steady := range []bool{false, true} {
		o := EncoderOptions(cfg, mon.Handle)
		o.Bitrate, o.Codec, o.KeyEvery, o.Steady = bitrate, capture.CodecH265, 0.5, steady
		enc, err := capture.Start(o)
		if err != nil {
			return err
		}
		stop := time.After(3 * time.Second)
		tick := time.NewTicker(100 * time.Millisecond)
		win.NudgeAt(mon.Rect)
		var sizes, keys []int
		var ts uint32
		cur, key, any := 0, false, false
	read:
		for {
			select {
			case pk, ok := <-enc.Packets():
				if !ok {
					break read
				}
				if len(pk.Data) < 12 {
					continue
				}
				t := uint32(pk.Data[4])<<24 | uint32(pk.Data[5])<<16 | uint32(pk.Data[6])<<8 | uint32(pk.Data[7])
				if any && t != ts {
					sizes = append(sizes, cur)
					if key {
						keys = append(keys, cur)
					}
					cur, key = 0, false
				}
				if !any || t != ts {
					key = capture.KeyframeStart(enc.Codec(), capture.Payload(pk.Data))
				}
				ts, any = t, true
				cur += len(pk.Data) - 12
			case <-tick.C:
				win.Nudge()
			case <-stop:
				break read
			}
		}
		tick.Stop()
		enc.Stop()
		win.NudgeOff()
		if len(sizes) == 0 {
			return fmt.Errorf("steady %v: no pictures came (%v)", steady, enc.Err())
		}
		biggest, total := 0, 0
		for _, n := range sizes {
			biggest = max(biggest, n)
			total += n
		}
		kb := make([]string, 0, len(keys))
		for _, n := range keys {
			kb = append(kb, fmt.Sprint(n>>10))
		}
		way := "as big as their quality needs"
		if steady {
			way = "each kept to its share"
		}
		all := make([]string, 0, len(sizes))
		for _, n := range sizes[:min(len(sizes), 24)] {
			all = append(all, fmt.Sprint(n>>10))
		}
		logf("%d Mbit/s, pictures %s: %d pictures, %d KB in all, the biggest %d KB; the first ones (KB): %s", bitrate/1_000_000, way, len(sizes), total>>10, biggest>>10, strings.Join(all, " "))
		_ = kb
	}
	return nil
}

// RateSelfTest counts the pictures an encoder set for hz a second gets from
// a monitor in two seconds while the screen is composed again every 2 ms:
// what the display's refresh rate and the capture let through. Nothing is
// sent anywhere.
func RateSelfTest(cfg Config, mon win.Monitor, hz int, logf func(string, ...any)) error {
	o := EncoderOptions(cfg, mon.Handle)
	o.Bitrate, o.Codec = 16_000_000, capture.CodecH265
	if hz > 60 {
		o.FPS, o.GOP = hz, 5*hz
	}
	enc, err := capture.Start(o)
	if err != nil {
		return err
	}
	defer enc.Stop()
	win.NudgeAt(mon.Rect)
	defer win.NudgeOff()
	tick := time.NewTicker(2 * time.Millisecond)
	defer tick.Stop()
	warm := time.After(700 * time.Millisecond)
	var stop <-chan time.Time
	var ts uint32
	any, counting, frames, bytes := false, false, 0, 0
	var first, last time.Time
	for {
		select {
		case pk, ok := <-enc.Packets():
			if !ok {
				return fmt.Errorf("the encoder ended: %v", enc.Err())
			}
			if len(pk.Data) < 12 || !counting {
				continue
			}
			t := uint32(pk.Data[4])<<24 | uint32(pk.Data[5])<<16 | uint32(pk.Data[6])<<8 | uint32(pk.Data[7])
			if !any || t != ts {
				frames++
				if !any {
					first = pk.At
				}
				last = pk.At
			}
			ts, any = t, true
			bytes += len(pk.Data) - 12
		case <-tick.C:
			win.Nudge()
		case <-warm:
			counting = true
			stop = time.After(2 * time.Second)
		case <-stop:
			if frames < 2 {
				return fmt.Errorf("no pictures came (%v)", enc.Err())
			}
			logf("encoder set for %d a second on %s: %d pictures in %v, %.0f a second, %d KB", max(hz, 60), mon.Device, frames, last.Sub(first).Round(time.Millisecond), float64(frames-1)/last.Sub(first).Seconds(), bytes>>10)
			return nil
		}
	}
}
