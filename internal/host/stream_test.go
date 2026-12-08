//go:build windows

package host

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"log"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/pion/rtp"

	"palmdesk/internal/capture"
)

// rtpPkt is an RTP packet as an encoder sends it.
func rtpPkt(seq uint16, ts uint32, marker bool, payload ...byte) capture.Packet {
	b := make([]byte, 12, 12+len(payload))
	b[0] = 0x80
	b[1] = capture.PayloadType
	if marker {
		b[1] |= 0x80
	}
	binary.BigEndian.PutUint16(b[2:], seq)
	binary.BigEndian.PutUint32(b[4:], ts)
	return capture.Packet{Data: append(b, payload...), At: time.Now()}
}

// H.264: an IDR slice, and a slice of another picture.
func h264Key(seq uint16, ts uint32) capture.Packet { return rtpPkt(seq, ts, true, 0x65, 0x88, 0x80) }
func h264P(seq uint16, ts uint32) capture.Packet   { return rtpPkt(seq, ts, true, 0x41, 0x9a, 0x02) }

// startLog is a stream's start function for tests: no encoder starts, but
// each try is noted. With holdFirst, the first try takes until it is
// closed (an encoder being started).
type startLog struct {
	mu        sync.Mutex
	kinds     []encKind
	tried     chan encKind
	holdFirst chan struct{}
}

func newStartLog() *startLog { return &startLog{tried: make(chan encKind, 16)} }

func (l *startLog) start(kind encKind) (*capture.Encoder, error) {
	l.mu.Lock()
	l.kinds = append(l.kinds, kind)
	hold := l.holdFirst
	if len(l.kinds) > 1 {
		hold = nil
	}
	l.mu.Unlock()
	select {
	case l.tried <- kind:
	default:
	}
	if hold != nil {
		<-hold
	}
	return nil, errors.New("no encoders in tests")
}

func (l *startLog) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.kinds)
}

func (l *startLog) list() []encKind {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]encKind(nil), l.kinds...)
}

// testStream is a stream whose encoders are slots made by the test (an
// encoder that has sent a picture: seen, so nothing asks its Encoder). It
// is closed when the test ends: nothing starts any more (an encoder that
// did not start is tried again, a keyframe waited for is asked for again).
func testStream(t *testing.T, l *startLog) *stream {
	st := &stream{t0: time.Now(), start: l.start, logf: func(string, ...any) {}}
	t.Cleanup(func() { closeStream(st) })
	return st
}

// closeStream closes a test's stream without stopping its encoders (the
// test's slots have none).
func closeStream(st *stream) {
	st.mu.Lock()
	st.closed = true
	if st.keyTimer != nil {
		st.keyTimer.Stop()
	}
	pc := st.pace
	st.mu.Unlock()
	if pc != nil {
		pc.stop()
	}
}

func slot(gen int, kind encKind) *encSlot {
	return &encSlot{gen: gen, kind: kind, codec: capture.CodecH264, fps: 60, at: time.Now().Add(-time.Minute), seen: true}
}

func stopPace(st *stream) {
	st.mu.Lock()
	pc := st.pace
	st.mu.Unlock()
	if pc != nil {
		pc.stop()
	}
}

// When the active encoder and a candidate break off together (the screen
// cannot be read), another one starts, whichever of them went first.
func TestEncoderStartsAgainAfterBothBrokeOff(t *testing.T) {
	broke := errors.New("ffmpeg: exited")
	for _, activeFirst := range []bool{true, false} {
		l := newStartLog()
		st := testStream(t, l)
		a, c := slot(1, kindNormal), slot(2, kindNormal)
		st.active, st.cand, st.live = a, c, true
		first, second := a, c
		if !activeFirst {
			first, second = c, a
		}
		st.ended(first, broke)
		if n := l.count(); n != 0 {
			t.Fatalf("active first %v: %d encoders started while the other still ran", activeFirst, n)
		}
		st.ended(second, broke)
		closeStream(st) // (that one does not start either: the next try would come 150 ms on)
		if got := l.list(); len(got) != 1 || got[0] != kindNormal {
			t.Fatalf("active first %v: started %v after both broke off, want one normal encoder", activeFirst, got)
		}
	}

	// Not live: an encoder of the kind that went last.
	l := newStartLog()
	st := testStream(t, l)
	sb := slot(1, kindStandby)
	st.active = sb
	st.ended(sb, broke)
	closeStream(st)
	if got := l.list(); len(got) != 1 || got[0] != kindStandby {
		t.Fatalf("held: started %v, want one standby encoder", got)
	}

	// One that was replaced (stopped by the stream) is no one's business.
	l = newStartLog()
	st = testStream(t, l)
	st.active, st.live = slot(2, kindNormal), true
	st.ended(slot(1, kindNormal), broke)
	if n := l.count(); n != 0 {
		t.Fatalf("an encoder no longer in the stream started %d others", n)
	}
}

// The last encoder breaks off while another is being started: that one
// takes its place. When it does not start either, another is tried; an
// encoder that does not start while another runs is nothing more.
func TestEncoderStartsAgainWhenTheNextDoesNotStart(t *testing.T) {
	l := newStartLog()
	l.holdFirst = make(chan struct{})
	st := testStream(t, l)
	a := slot(1, kindNormal)
	st.active, st.live = a, true
	go st.run(kindNormal) // for a keyframe, say
	select {
	case <-l.tried:
	case <-time.After(time.Second):
		t.Fatal("the encoder was not started")
	}
	st.ended(a, errors.New("ffmpeg: exited"))
	select {
	case <-l.tried:
		t.Fatal("another encoder was started while one was being started")
	case <-time.After(50 * time.Millisecond):
	}
	close(l.holdFirst) // and that one does not start
	select {
	case k := <-l.tried:
		if k != kindNormal {
			t.Fatalf("tried a %v encoder for the phone that watches", k)
		}
	case <-time.After(time.Second):
		t.Fatal("no encoder was tried after the last one broke off and the next did not start")
	}
	closeStream(st)

	// An encoder runs: one that does not start beside it is tried no more.
	l = newStartLog()
	st = testStream(t, l)
	st.active, st.live = slot(1, kindNormal), true
	st.run(kindNormal)
	time.Sleep(50 * time.Millisecond)
	if n := l.count(); n != 1 {
		t.Fatalf("an encoder that did not start beside a running one was tried %d times", n)
	}
}

// A standby encoder that ended before a session came is not taken over:
// nothing would tell the session that it ended, and when the encoder the
// session starts next broke off, it would wait for the dead one for ever.
// One that was taken over tells the session when it ends.
func TestStandbyThatEndedIsNotTakenOver(t *testing.T) {
	sb := &standby{enc: &capture.Encoder{}}
	sb.over(errors.New("ffmpeg: exited"))
	st := testStream(t, newStartLog())
	if st.adopt(sb) || st.running() {
		t.Fatal("a standby encoder that had ended was taken over")
	}

	sb = &standby{enc: &capture.Encoder{}}
	var heard error
	if _, ok := sb.handOver(func(capture.Packet) {}, func(err error) { heard = err }); !ok {
		t.Fatal("a standby encoder that runs was not handed over")
	}
	broke := errors.New("ffmpeg: exited")
	sb.over(broke)
	if heard != broke {
		t.Fatalf("the session heard %v when its standby encoder ended, want %v", heard, broke)
	}
}

// Going live with nothing held, what the running encoder sends next builds
// on pictures the phone never got: nothing goes out until a keyframe, and
// no sequence number is spent on what is left out.
func TestGoingLiveWithNothingHeldWaitsForAKeyframe(t *testing.T) {
	l := newStartLog()
	st := testStream(t, l)
	defer stopPace(st)
	var sent []uint16
	st.tap = func(p *rtp.Packet) { sent = append(sent, p.SequenceNumber) }
	a := slot(1, kindStandby)
	st.active = a
	st.goLive()
	select {
	case k := <-l.tried:
		if k != kindNormal {
			t.Fatalf("going live started a %v encoder", k)
		}
	case <-time.After(time.Second):
		t.Fatal("going live with nothing held did not start an encoder for a keyframe")
	}
	if st.phoneHasNewest() {
		t.Error("the phone is said to have the newest picture while what is sent waits for a keyframe")
	}
	st.packet(a, h264P(100, 9000))
	st.packet(a, h264P(101, 9300))
	if len(sent) != 0 {
		t.Fatalf("%d packets building on pictures the phone never got went out", len(sent))
	}
	st.packet(a, h264Key(102, 9600))
	st.packet(a, h264P(103, 9900))
	if len(sent) != 2 || sent[0] != 0 || sent[1] != 1 {
		t.Fatalf("sent %v, want the keyframe and the picture after it as 0 and 1", sent)
	}
}

// A keyframe waited for that does not come is asked for again by a timer,
// though no packet comes (a still screen). An encoder started for it that
// has not sent it yet is given keyWaitFor before another replaces it.
func TestKeyframeWaitedForIsAskedForAgain(t *testing.T) {
	l := newStartLog()
	st := testStream(t, l)
	a := slot(1, kindStandby)
	st.active = a
	st.goLive() // nothing held: an encoder is started for a keyframe...
	select {
	case <-l.tried: // ...which does not start
	case <-time.After(time.Second):
		t.Fatal("going live with nothing held started no encoder")
	}
	st.mu.Lock()
	armed := st.keyTimer != nil
	st.mu.Unlock()
	if !armed {
		t.Fatal("nothing asks for the keyframe again")
	}
	// asked has the keyframe asked for d ago; rekey is the timer firing.
	asked := func(d time.Duration) {
		st.mu.Lock()
		st.keyAsked = time.Now().Add(-d)
		st.mu.Unlock()
	}
	none := func(what string) {
		t.Helper()
		select {
		case <-l.tried:
			t.Fatal(what)
		case <-time.After(50 * time.Millisecond):
		}
	}
	one := func(what string) {
		t.Helper()
		select {
		case k := <-l.tried:
			if k != kindNormal {
				t.Fatalf("a %v encoder for the phone that watches", k)
			}
		case <-time.After(time.Second):
			t.Fatal(what)
		}
	}
	asked(rekeyAfter / 2)
	st.rekey()
	none("asked again before rekeyAfter")
	asked(rekeyAfter + time.Millisecond)
	st.rekey()
	one("the keyframe that did not come was not asked for again")

	c := slot(2, kindNormal)
	c.seen, c.at = false, time.Now().Add(-2*keyComingFor)
	st.mu.Lock()
	st.cand = c
	st.mu.Unlock()
	asked(rekeyAfter + time.Millisecond)
	st.rekey()
	none("an encoder about to send the keyframe was replaced")
	st.mu.Lock()
	c.at = time.Now().Add(-keyWaitFor - time.Second)
	st.mu.Unlock()
	asked(rekeyAfter + time.Millisecond)
	st.rekey()
	one("an encoder that took longer than keyWaitFor for the keyframe was not replaced")

	// The keyframe came: nothing more is asked for.
	st.packet(a, h264Key(1, 3000))
	asked(rekeyAfter + time.Millisecond)
	st.rekey()
	none("asked for a keyframe after one came")
}

// With something held, going live sends it and nothing waits.
func TestGoingLiveSendsWhatIsHeld(t *testing.T) {
	l := newStartLog()
	st := testStream(t, l)
	defer stopPace(st)
	var sent []uint16
	st.tap = func(p *rtp.Packet) { sent = append(sent, p.SequenceNumber) }
	a := slot(1, kindNormal)
	st.active = a
	st.packet(a, h264Key(1, 3000))
	st.packet(a, h264P(2, 3300))
	st.goLive()
	st.packet(a, h264P(3, 3600))
	if len(sent) != 3 || st.needKey {
		t.Fatalf("sent %v (waiting for a keyframe: %v), want the two held and the next", sent, st.needKey)
	}
}

// How many frames are held follows the encoder's rate: as many as come
// between a standby encoder's keyframes, and some.
func TestHeldFramesFor(t *testing.T) {
	for _, c := range []struct{ fps, want int }{{0, 45}, {60, 45}, {90, 60}, {120, 75}} {
		if got := heldFramesFor(c.fps); got != c.want {
			t.Errorf("heldFramesFor(%d) = %d, want %d", c.fps, got, c.want)
		}
	}
	// At 120 a second the 60 frames between a standby's keyframes are kept.
	l := newStartLog()
	st := testStream(t, l)
	a := slot(1, kindStandby)
	a.fps = 120
	st.active = a
	st.packet(a, h264Key(0, 0))
	for i := 1; i < 60; i++ {
		st.packet(a, h264P(uint16(i), uint32(i*750)))
	}
	if st.heldFrames != 60 {
		t.Fatalf("%d frames held at 120 a second, want all 60 since the keyframe", st.heldFrames)
	}
}

// The standby encoder a session leaves behind keeps what it encoded since
// its latest keyframe, in H.265 as in H.264.
func TestStandbyKeepsFromTheLatestKeyframe(t *testing.T) {
	h265Key := func(seq uint16, ts uint32) capture.Packet {
		return rtpPkt(seq, ts, false, 48<<1, 1, 0, 3, 32<<1, 1, 0xaa) // VPS in an aggregation packet
	}
	h265Idr := func(seq uint16, ts uint32) capture.Packet { return rtpPkt(seq, ts, true, 19<<1, 1, 0xaa) }
	h265P := func(seq uint16, ts uint32) capture.Packet { return rtpPkt(seq, ts, true, 1<<1, 1, 0xbb) }

	sb := &standby{}
	sb.keepLocked(h265P(1, 100), capture.CodecH265, 45) // nothing to start from yet
	sb.keepLocked(h265Key(2, 200), capture.CodecH265, 45)
	sb.keepLocked(h265Idr(3, 200), capture.CodecH265, 45) // same picture: kept on
	sb.keepLocked(h265P(4, 300), capture.CodecH265, 45)
	if len(sb.kept) != 3 || sb.frames != 2 {
		t.Fatalf("H.265: kept %d packets, %d frames, want 3 and 2", len(sb.kept), sb.frames)
	}
	sb.keepLocked(h265Key(5, 400), capture.CodecH265, 45) // a newer keyframe
	if len(sb.kept) != 1 {
		t.Fatalf("H.265: %d packets kept after a newer keyframe, want 1", len(sb.kept))
	}
	// Past most frames since the keyframe: nothing kept.
	for i := 0; i < 4; i++ {
		sb.keepLocked(h265P(uint16(6+i), uint32(500+i*100)), capture.CodecH265, 3)
	}
	if len(sb.kept) != 0 {
		t.Fatalf("%d packets kept past the most frames", len(sb.kept))
	}

	sb = &standby{}
	sb.keepLocked(h264Key(1, 100), capture.CodecH264, 45)
	sb.keepLocked(h264P(2, 200), capture.CodecH264, 45)
	if len(sb.kept) != 2 {
		t.Fatalf("H.264: kept %d packets, want 2", len(sb.kept))
	}
}

// A keyframe is on its way while an encoder is being started, a candidate
// has one in hand, or an encoder started moments ago has sent nothing yet.
func TestKeyComing(t *testing.T) {
	l := newStartLog()
	st := testStream(t, l)
	st.active = slot(1, kindNormal)
	if st.keyComing() {
		t.Fatal("an encoder long running: no keyframe on its way")
	}
	c := slot(2, kindNormal)
	c.at, c.seen = time.Now(), false
	st.cand = c
	if !st.keyComing() {
		t.Fatal("a candidate started now: its keyframe is on its way")
	}
	c.at = time.Now().Add(-2 * keyComingFor)
	if st.keyComing() {
		t.Fatal("a candidate that started long ago and sent nothing: no keyframe to wait for")
	}
	st.candHeld = []heldPkt{{key: true}}
	if !st.keyComing() {
		t.Fatal("a candidate with its keyframe in hand")
	}
	st.cand, st.candHeld = nil, nil
	st.active.seen, st.active.at = false, time.Now()
	if !st.keyComing() {
		t.Fatal("an active encoder started now that sent nothing yet")
	}
	st.active.seen = true
	st.starting = 1
	if !st.keyComing() || !st.running() {
		t.Fatal("an encoder being started")
	}
	st.starting, st.active = 0, nil
	if st.running() {
		t.Fatal("running without an encoder")
	}
}

// A line that does not take what is sent (a full TCP connection to the
// relay): when sending is far behind as a frame begins, what has not begun
// to go out is cut, nothing more goes out until a keyframe, which is asked
// for once the line took what was left, and the sequence numbers that went
// out run on without a gap.
func TestSendingFarBehindIsCut(t *testing.T) {
	l := newStartLog()
	st := testStream(t, l)
	st.live = true
	a := slot(1, kindNormal)
	st.active = a
	pc := newPacer(3_000_000, false, nil)
	defer pc.stop()
	writing := make(chan struct{})
	release := make(chan struct{})
	var once sync.Once
	var mu sync.Mutex
	var wrote []uint16
	pc.wrote = func(seq uint16) {
		once.Do(func() { close(writing) })
		<-release // the line takes nothing until released
		mu.Lock()
		if len(wrote) == 0 || wrote[len(wrote)-1] != seq { // (not the tail sent again)
			wrote = append(wrote, seq)
		}
		mu.Unlock()
	}
	st.pace, st.bitrate = pc, 3_000_000

	// Frame 1, of two packets: the first is being written, and waits.
	st.packet(a, rtpPkt(1, 100, false, 0x41, 0x9a))
	select {
	case <-writing:
	case <-time.After(time.Second):
		t.Fatal("the pacer wrote nothing")
	}
	// The rest of frame 1, frames 2 and 3.
	st.packet(a, rtpPkt(2, 100, true, 0x41, 0x9b))
	st.packet(a, h264P(3, 200))
	st.packet(a, h264P(4, 300))
	// The write has waited long.
	pc.noteSending(time.Now().Add(-2 * shedAfter))

	st.packet(a, h264P(5, 400)) // a frame begins
	st.mu.Lock()
	needKey, seq, cuts := st.needKey, st.seq, st.cuts
	st.mu.Unlock()
	if !needKey || cuts != 1 {
		t.Fatalf("far behind: waiting for a keyframe %v, cuts %d", needKey, cuts)
	}
	if seq != 2 {
		t.Fatalf("next sequence number %d after the cut, want 2 (frames 2 and 3 cut, frame 1 going out)", seq)
	}
	st.packet(a, h264P(6, 500))
	if l.count() != 0 {
		t.Fatal("a keyframe was asked for before the line took what was left")
	}
	close(release) // the line takes it
	select {
	case k := <-l.tried:
		if k != kindNormal {
			t.Fatalf("asked a %v encoder for the keyframe", k)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no keyframe asked for once the line took what was left")
	}
	st.packet(a, h264Key(7, 600))
	st.packet(a, h264P(8, 700))
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(wrote)
		mu.Unlock()
		if n >= 4 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(wrote) < 4 {
		t.Fatalf("wrote %v", wrote)
	}
	for i, s := range wrote[:4] {
		if s != uint16(i) {
			t.Fatalf("wrote %v, want 0 1 2 3: frame 1, then the keyframe and the picture after it", wrote)
		}
	}
}

// Behind, but with a keyframe waiting to go out: nothing is cut, it starts
// the picture afresh.
func TestSendingBehindWithAKeyframeWaiting(t *testing.T) {
	l := newStartLog()
	st := testStream(t, l)
	st.live = true
	a := slot(1, kindNormal)
	st.active = a
	pc := idlePacer(3_000_000) // nothing goes out
	st.pace = pc
	st.packet(a, h264P(1, 100))
	st.packet(a, h264Key(2, 200))
	pc.mu.Lock()
	pc.q[0].due = time.Now().Add(-2 * shedAfter)
	pc.mu.Unlock()
	st.packet(a, h264P(3, 300))
	if st.needKey || st.cuts != 0 || len(pc.q) != 3 {
		t.Fatalf("with a keyframe waiting: waiting for one %v, cuts %d, %d queued", st.needKey, st.cuts, len(pc.q))
	}
}

// After frames are cut, the keyframe the picture goes on from is asked for
// once the line has taken what was left (drained), however long that takes:
// one asked for sooner would wait behind it, old by the time it went out,
// and the frames after it could not be cut while it waited. Until then the
// timer that asks again for a keyframe that does not come leaves it be, and
// so does the phone's key frame request (keyComing).
func TestKeyframeAfterACutWaitsForTheLine(t *testing.T) {
	l := newStartLog()
	st := testStream(t, l)
	st.live = true
	a := slot(1, kindNormal)
	st.active = a
	pc := idlePacer(3_000_000) // the line takes nothing until the test says so
	st.pace = pc

	// A big frame (three packets here) and one after it; the first packet
	// is being written, and has waited long.
	st.packet(a, rtpPkt(1, 100, false, 0x41, 0x9a))
	st.packet(a, rtpPkt(2, 100, false, 0x41, 0x9b))
	st.packet(a, rtpPkt(3, 100, true, 0x41, 0x9c))
	st.packet(a, h264P(4, 200))
	pc.mu.Lock()
	pc.last, pc.haveLast = pc.q[0], true
	pc.queued -= len(pc.q[0].pkt.Payload) + 12
	pc.q = pc.q[1:]
	pc.mu.Unlock()
	pc.noteSending(time.Now().Add(-2 * shedAfter))

	st.packet(a, h264P(5, 300)) // a frame begins: the one after the big frame is cut
	st.mu.Lock()
	needKey, cuts, seq := st.needKey, st.cuts, st.seq
	st.mu.Unlock()
	if !needKey || cuts != 1 || seq != 3 {
		t.Fatalf("far behind: waiting for a keyframe %v, cuts %d, next sequence number %d (want 3: the rest of the big frame goes on)", needKey, cuts, seq)
	}
	pc.mu.Lock()
	drained := pc.onEmpty
	pc.mu.Unlock()
	if drained == nil {
		t.Fatal("nothing hears when the line has taken what was left")
	}
	none := func(what string) {
		t.Helper()
		select {
		case <-l.tried:
			t.Fatal(what)
		case <-time.After(50 * time.Millisecond):
		}
	}

	// The rest of the big frame takes longer than rekeyAfter to go out.
	st.mu.Lock()
	st.keyAsked = time.Now().Add(-rekeyAfter - time.Millisecond)
	st.mu.Unlock()
	st.rekey()
	none("a keyframe was asked for again before the line took what was left")
	if !st.keyComing() {
		t.Error("the phone's key frame request would have an encoder started before the line took what was left")
	}
	st.packet(a, h264P(6, 400))
	none("a frame that was not sent had a keyframe asked for")

	drained() // the line took it
	st.mu.Lock()
	still := st.keyDrain
	st.mu.Unlock()
	if still {
		t.Error("the line took what was left, and the keyframe still waits for it")
	}
	select {
	case k := <-l.tried:
		if k != kindNormal {
			t.Fatalf("asked a %v encoder for the keyframe", k)
		}
	case <-time.After(time.Second):
		t.Fatal("no keyframe asked for once the line took what was left")
	}
	// The timer asks again rekeyAfter after that, not at once.
	st.rekey()
	none("the keyframe was asked for again at once")
	st.mu.Lock()
	st.keyAsked = time.Now().Add(-rekeyAfter - time.Millisecond)
	st.mu.Unlock()
	st.rekey()
	select {
	case <-l.tried:
	case <-time.After(time.Second):
		t.Fatal("the keyframe that did not come was not asked for again")
	}
}

// cutStream has a's encoder send live over a line that takes nothing until
// the test says so, and fall far behind: as a frame begins the one after a
// big frame is cut, and the stream waits for the line to take the rest of
// that big frame (keyDrain) before it asks for a keyframe (see
// TestKeyframeAfterACutWaitsForTheLine). drained is what the pacer runs
// once the line has taken it.
func cutStream(t *testing.T, st *stream, a *encSlot) (drained func()) {
	t.Helper()
	pc := idlePacer(3_000_000)
	st.mu.Lock()
	st.live, st.active = true, a
	st.pace, st.bitrate = pc, 3_000_000
	st.mu.Unlock()
	st.packet(a, rtpPkt(1, 100, false, 0x41, 0x9a)) // a big frame...
	st.packet(a, rtpPkt(2, 100, true, 0x41, 0x9b))
	st.packet(a, h264P(3, 200)) // ...and one after it
	pc.mu.Lock()
	pc.last, pc.haveLast = pc.q[0], true // the big frame's first packet is being written...
	pc.queued -= len(pc.q[0].pkt.Payload) + 12
	pc.q = pc.q[1:]
	pc.mu.Unlock()
	pc.noteSending(time.Now().Add(-2 * shedAfter)) // ...and has waited long
	st.packet(a, h264P(4, 300))                    // a frame begins
	st.mu.Lock()
	cut := st.needKey && st.keyDrain && st.cuts == 1
	st.mu.Unlock()
	pc.mu.Lock()
	drained = pc.onEmpty
	pc.mu.Unlock()
	if !cut || drained == nil {
		t.Fatal("sending far behind: nothing was cut")
	}
	return drained
}

// waitState reports whether the stream waits for a keyframe, for the line
// to take what was left after frames were cut, and with a restart due then.
func waitState(st *stream) (needKey, keyDrain, due bool) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.needKey, st.keyDrain, st.restartDue
}

// A restart asked for while the line still takes what was left after frames
// were cut (for a lower ceiling, the path, the quality, a fresh picture)
// starts its encoder once the line has taken it, with the settings of then,
// though one started before is on its way. Started at once, its keyframe
// would wait behind what was left, and the frames after it could not be cut
// while it waited. Till then no keyframe of the encoders it replaces ends
// the wait. What ends the wait otherwise takes the restart along: holding
// the picture starts it at once, idling drops it. At any other time a
// restart starts at once, as before.
func TestRestartWaitsForTheLine(t *testing.T) {
	none := func(l *startLog, what string) {
		t.Helper()
		select {
		case <-l.tried:
			t.Fatal(what)
		case <-time.After(50 * time.Millisecond):
		}
	}
	one := func(l *startLog, want encKind, what string) {
		t.Helper()
		select {
		case k := <-l.tried:
			if k != want {
				t.Fatalf("%s: a %v encoder, want %v", what, k, want)
			}
		case <-time.After(time.Second):
			t.Fatal(what)
		}
	}

	l := newStartLog()
	st := testStream(t, l)
	var logMu sync.Mutex
	var logged []string
	st.logf = func(format string, args ...any) {
		logMu.Lock()
		logged = append(logged, fmt.Sprintf(format, args...))
		logMu.Unlock()
	}
	said := func(what string) bool {
		logMu.Lock()
		defer logMu.Unlock()
		for _, s := range logged {
			if strings.Contains(s, what) {
				return true
			}
		}
		return false
	}
	a := slot(1, kindNormal)
	drained := cutStream(t, st, a)
	c := slot(2, kindNormal) // started a moment before, with the settings of then: its keyframe is on its way
	c.at, c.seen = time.Now(), false
	st.mu.Lock()
	st.cand = c
	st.mu.Unlock()
	st.restart()
	none(l, "an encoder started while the line still took what was left")
	if _, _, due := waitState(st); !due {
		t.Fatal("the restart asked for while the line took what was left was not put off till it has")
	}
	// The running encoder's next keyframe (by the clock, say) comes.
	st.mu.Lock()
	seq := st.seq
	st.mu.Unlock()
	st.packet(a, h264Key(5, 400))
	st.packet(a, h264P(6, 500))
	st.mu.Lock()
	sent := st.seq - seq
	st.mu.Unlock()
	if needKey, keyDrain, due := waitState(st); !needKey || !keyDrain || !due || sent != 0 {
		t.Fatalf("a keyframe of the encoder to be replaced: %d packets sent, waiting for a keyframe %v, for the line %v, restart due %v", sent, needKey, keyDrain, due)
	}
	const putOff = "the new encoder put off till then starts now"
	if said(putOff) {
		t.Fatal("the log says the encoder put off started before the line took what was left")
	}
	drained() // the line took it
	one(l, kindNormal, "no encoder started once the line took what was left, with one of before on its way")
	if needKey, keyDrain, due := waitState(st); !needKey || keyDrain || due {
		t.Fatalf("once the line took what was left: waiting for a keyframe %v (want true), for the line %v, restart due %v", needKey, keyDrain, due)
	}
	if !said(putOff) {
		t.Error("the log does not say that the encoder put off starts")
	}
	st.restart()
	one(l, kindNormal, "a restart once the line took what was left did not start at once")

	// With no restart asked for, a keyframe that comes while the line takes
	// what was left ends the wait, as before.
	l = newStartLog()
	st = testStream(t, l)
	a = slot(1, kindNormal)
	cutStream(t, st, a)
	st.packet(a, h264Key(5, 400))
	if needKey, keyDrain, _ := waitState(st); needKey || keyDrain {
		t.Fatal("a keyframe did not end the wait with no restart asked for")
	}

	// Held meanwhile (the app went to the background): the encoder asked for
	// starts at once, a standby one, though the active one is of that kind
	// (with the settings of before); once the line took what was left,
	// nothing more starts.
	l = newStartLog()
	st = testStream(t, l)
	drained = cutStream(t, st, slot(1, kindStandby))
	st.restart()
	none(l, "an encoder started while the line still took what was left")
	st.hold(kindStandby)
	one(l, kindStandby, "holding the picture did not start the encoder asked for")
	if needKey, keyDrain, due := waitState(st); needKey || keyDrain || due {
		t.Fatalf("held: waiting for a keyframe %v, for the line %v, restart due %v", needKey, keyDrain, due)
	}
	drained()
	none(l, "another encoder started once the line took what was left, after the picture was held")

	// Idled meanwhile (the display changes, say): the restart is dropped,
	// and the next one starts at once (as reconfigure has it, once the
	// display is set up).
	l = newStartLog()
	st = testStream(t, l)
	drained = cutStream(t, st, slot(1, kindNormal))
	st.restart()
	st.mu.Lock()
	st.active = nil // (the test's encoder has nothing to stop)
	st.mu.Unlock()
	st.idle()
	if needKey, keyDrain, due := waitState(st); needKey || keyDrain || due {
		t.Fatalf("idled: waiting for a keyframe %v, for the line %v, restart due %v", needKey, keyDrain, due)
	}
	drained()
	none(l, "an encoder started once the line took what was left, after the stream was idled")
	st.restart()
	one(l, kindNormal, "a restart after idling did not start at once")
	closeStream(st) // (that one does not start: with none running it would be tried again)
}

// How long sending has been behind, as the receiver reports see it: from
// the first report that found it so, while no report finds it on time;
// frames cut since the report before count as behind. Reports close
// together see no longer than the time between them.
func TestBehindSince(t *testing.T) {
	st := testStream(t, newStartLog())
	pc := idlePacer(3_000_000) // nothing goes out
	st.pace = pc
	t0 := time.Now()
	at := func(ms int) time.Time { return t0.Add(time.Duration(ms) * time.Millisecond) }
	setLate := func(d time.Duration) {
		pc.mu.Lock()
		pc.q = nil
		if d > 0 {
			pc.q = []paced{pacedPkt(1, true, false)}
			pc.q[0].due = time.Now().Add(-d)
		}
		pc.mu.Unlock()
	}

	if late, since := st.behind(at(0)); late != 0 || !since.IsZero() {
		t.Fatalf("nothing waiting: %v late, behind since %v", late, since)
	}
	setLate(2 * behindSome)
	for _, ms := range []int{1000, 1010, 1020} {
		if _, since := st.behind(at(ms)); !since.Equal(at(1000)) {
			t.Fatalf("report at %d ms: behind since %v, want the first report that found it (1000 ms)", ms, since.Sub(t0))
		}
	}
	setLate(behindSome / 2)
	if _, since := st.behind(at(2000)); !since.IsZero() {
		t.Fatal("a report that found sending on time did not end it")
	}
	// Frames cut since the report before: behind, however little waits now.
	setLate(0)
	st.mu.Lock()
	st.cuts++
	st.mu.Unlock()
	if _, since := st.behind(at(3000)); !since.Equal(at(3000)) {
		t.Fatal("frames cut since the report before did not count as behind")
	}
	if _, since := st.behind(at(4000)); !since.IsZero() {
		t.Fatal("the same cut counted twice")
	}
	// Another block of the same report sees nothing new: it does not end
	// what the first found.
	st.mu.Lock()
	st.cuts++
	st.mu.Unlock()
	st.behind(at(5000))
	if _, since := st.behind(at(5001)); !since.Equal(at(5000)) {
		t.Fatalf("another block of the same report: behind since %v, want 5000 ms", since)
	}
	if _, since := st.behind(at(6000)); !since.IsZero() {
		t.Fatal("a report a second later that found sending on time did not end it")
	}
}

// The phone's key frame request: when no encoder runs, one starts, though
// the screen was still and the phone has the last packet sent (which
// otherwise means nothing is lost); when an encoder started moments ago,
// its keyframe is waited for.
func TestKeyframeRequest(t *testing.T) {
	newSess := func() (*Session, *startLog) {
		l := newStartLog()
		s := &Session{st: testStream(t, l), log: log.New(io.Discard, "", 0), videoReady: true, connected: true}
		s.st.seq, s.st.phoneSeq, s.st.phoneSeqKnown = 40, 39, true
		s.st.lastWrite = time.Now().Add(-time.Minute)
		return s, l
	}
	s, l := newSess()
	s.onKeyframeRequest()
	select {
	case <-l.tried:
	case <-time.After(time.Second):
		t.Fatal("no encoder runs, and the phone's request started none")
	}
	closeStream(s.st) // (that one does not start: it would be tried again)

	// Not while the display changes, or the app is in the background.
	for _, c := range []struct {
		name         string
		busy, paused bool
		connected    bool
	}{{"display change", true, false, true}, {"background", false, true, true}, {"not connected", false, false, false}} {
		s, l = newSess()
		s.displayBusy, s.paused, s.connected = c.busy, c.paused, c.connected
		s.onKeyframeRequest()
		time.Sleep(20 * time.Millisecond)
		if n := l.count(); n != 0 {
			t.Errorf("%s: the request started %d encoders", c.name, n)
		}
	}

	// An encoder runs and the phone misses packets, but a candidate started
	// a moment ago (for loss, the path...): its keyframe will do.
	s, l = newSess()
	s.st.phoneSeq = 30
	s.st.active = slot(1, kindNormal)
	c := slot(2, kindNormal)
	c.at, c.seen = time.Now(), false
	s.st.cand = c
	s.onKeyframeRequest()
	time.Sleep(20 * time.Millisecond)
	if n := l.count(); n != 0 {
		t.Fatalf("the request replaced a candidate about to send its keyframe (%d started)", n)
	}
	// Without one, a fresh encoder starts.
	s.st.cand = nil
	s.onKeyframeRequest()
	select {
	case <-l.tried:
	case <-time.After(time.Second):
		t.Fatal("the request started no encoder")
	}

	// Frames were cut and the line still takes what was left: the keyframe
	// is asked for once it has (see stream.drained), not for the request.
	s, l = newSess()
	s.st.active = slot(1, kindNormal)
	s.st.mu.Lock()
	s.st.waitKeyLocked(true)
	s.st.mu.Unlock()
	s.onKeyframeRequest()
	time.Sleep(20 * time.Millisecond)
	if n := l.count(); n != 0 {
		t.Fatalf("the request started %d encoders while the line took what was left after a cut", n)
	}
}

// sentPkt is a packet as the stream sent it (see tapSent).
type sentPkt struct {
	seq    uint16
	ts     uint32
	marker bool
}

// tapSent has st note every packet it sends.
func tapSent(st *stream) *[]sentPkt {
	var sent []sentPkt
	st.tap = func(p *rtp.Packet) { sent = append(sent, sentPkt{p.SequenceNumber, p.Timestamp, p.Marker}) }
	return &sent
}

// arrived has a packet come ms after t0: a frame it begins goes out at that
// time (at 90 kHz, 90 a millisecond), unless that is not later than the
// frame before.
func arrived(pk capture.Packet, t0 time.Time, ms int) capture.Packet {
	pk.At = t0.Add(time.Duration(ms) * time.Millisecond)
	return pk
}

// A packet begins a frame after one with the marker, though it has the same
// timestamp, or after one with another timestamp (the marker lost on the way
// from FFmpeg); not after one of its own frame.
func TestBeginsFrame(t *testing.T) {
	for _, c := range []struct {
		what    string
		prev, p capture.Packet
		want    bool
	}{
		{"after a frame, with its timestamp", h264P(1, 3000), h264P(2, 3000), true},
		{"after a frame, with another timestamp", h264P(1, 3000), h264P(2, 4500), true},
		{"within a frame", rtpPkt(1, 3000, false, 0x41, 0x9a), rtpPkt(2, 3000, true, 0x41, 0x9b), false},
		{"with another timestamp, the marker before it lost", rtpPkt(1, 3000, false, 0x41, 0x9a), h264P(2, 4500), true},
	} {
		if got := beginsFrame(c.prev.Data, c.p.Data); got != c.want {
			t.Errorf("%s: begins a frame %v, want %v", c.what, got, c.want)
		}
	}
}

// Frames are told apart by the RTP marker, which FFmpeg's timestamp cannot
// do alone: two frames in a row may share one (ddagrab times a picture by
// when it began to wait for it, to 1/FPS). The timestamp tells a frame from
// the one before when that one's end was lost on the way from FFmpeg. Each
// frame goes out at a time of its own, later than the frame before, and the
// packets of one frame at the same time. A frame goes out at the time its
// first packet came, as before, unless that is not later than the frame
// before.
func TestFramesGoOutAtTimesOfTheirOwn(t *testing.T) {
	st := testStream(t, newStartLog())
	a := slot(1, kindNormal)
	st.active, st.live = a, true
	st.pace = idlePacer(3_000_000) // nothing goes out
	sent := tapSent(st)
	const ms = 90 // a millisecond at 90 kHz
	steps := []struct {
		what string
		pk   capture.Packet
		at   int    // when it came, in milliseconds
		want uint32 // the time it goes out at
	}{
		{"a keyframe", h264Key(1, 3000), 10, 10 * ms},
		{"a frame with the keyframe's timestamp", h264P(2, 3000), 20, 20 * ms},
		{"another with it, come at the same moment", h264P(3, 3000), 20, 20*ms + 1},
		{"a frame of three packets: the first", rtpPkt(4, 4500, false, 0x41, 0x9a), 30, 30 * ms},
		{"its second", rtpPkt(5, 4500, false, 0x41, 0x9b), 31, 30 * ms},
		{"its last, with the marker", rtpPkt(6, 4500, true, 0x41, 0x9c), 32, 30 * ms},
		{"a frame of two with the same timestamp: the first", rtpPkt(7, 4500, false, 0x41, 0x9a), 40, 40 * ms},
		{"its last", rtpPkt(8, 4500, true, 0x41, 0x9b), 41, 40 * ms},
		{"a frame with a timestamp of its own", h264P(9, 6000), 50, 50 * ms},
		{"a frame of two with one of its own: the first", rtpPkt(10, 7500, false, 0x41, 0x9a), 60, 60 * ms},
		{"its last", rtpPkt(11, 7500, true, 0x41, 0x9b), 61, 60 * ms},
		{"a frame with one of its own, come as the frame before began", h264P(12, 9000), 60, 60*ms + 1},
		{"a frame whose end was lost on the way from FFmpeg", rtpPkt(13, 10500, false, 0x41, 0x9a), 70, 70 * ms},
		{"the next, with a timestamp of its own", h264P(14, 12000), 80, 80 * ms},
	}
	frames := int64(0)
	for i, s := range steps {
		st.packet(a, arrived(s.pk, st.t0, s.at))
		if len(*sent) != i+1 {
			t.Fatalf("%s: %d packets sent, want %d", s.what, len(*sent), i+1)
		}
		marker := s.pk.Data[1]&0x80 != 0
		if got := (*sent)[i]; got != (sentPkt{uint16(i), s.want, marker}) {
			t.Fatalf("%s: went out as %d at %d (marker %v), want %d at %d", s.what, got.seq, got.ts, got.marker, i, s.want)
		}
		if marker {
			frames++
		}
	}
	if n, _, _ := st.stats(); n != frames {
		t.Errorf("%d frames counted, want %d", n, frames)
	}
}

// Packets left out while the stream waits for a keyframe (see needKey) do
// not have the keyframe go out at the time of the frame sent before it,
// though FFmpeg gave all of them the same timestamp.
func TestKeyframeAfterAWaitGoesOutAtATimeOfItsOwn(t *testing.T) {
	st := testStream(t, newStartLog())
	a := slot(1, kindNormal)
	st.active, st.live = a, true
	st.pace = idlePacer(3_000_000) // nothing goes out
	sent := tapSent(st)
	st.packet(a, arrived(h264P(1, 3000), st.t0, 10))
	st.mu.Lock()
	st.waitKeyLocked(false) // (as going live with nothing held, or a cut)
	st.mu.Unlock()
	st.packet(a, arrived(rtpPkt(2, 3000, false, 0x41, 0x9a), st.t0, 20)) // left out
	st.packet(a, arrived(rtpPkt(3, 3000, true, 0x41, 0x9b), st.t0, 21))  // left out
	st.packet(a, arrived(h264Key(4, 3000), st.t0, 30))
	want := []sentPkt{{0, 10 * 90, true}, {1, 30 * 90, true}}
	if got := *sent; len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("sent %v, want %v: the keyframe at the time it came", got, want)
	}
}

// What is held for a phone that is not ready begins at the latest keyframe,
// though FFmpeg gave it the timestamp of the frame before (so does what a
// standby encoder keeps), and goes out a frame at a time, each at a time of
// its own, the last just before going live.
func TestHeldFramesWithOneTimestamp(t *testing.T) {
	st := testStream(t, newStartLog())
	st.t0 = time.Now().Add(-time.Second) // (time enough since the start to time what is held back from now)
	a := slot(1, kindNormal)
	st.active = a
	st.packet(a, h264Key(1, 3000))
	st.packet(a, h264P(2, 6000))
	st.packet(a, h264Key(3, 6000)) // a keyframe with the timestamp of the frame before
	if len(st.held) != 1 || st.heldFrames != 1 {
		t.Fatalf("%d packets of %d frames held after a keyframe with the timestamp of the frame before, want the keyframe alone", len(st.held), st.heldFrames)
	}
	st.packet(a, h264P(4, 6000))
	st.packet(a, rtpPkt(5, 7500, false, 0x41, 0x9a))
	st.packet(a, rtpPkt(6, 7500, true, 0x41, 0x9b))
	st.pace = idlePacer(3_000_000) // nothing goes out
	sent := tapSent(st)
	st.goLive()
	now := time.Since(st.t0).Microseconds() * 9 / 100
	got := *sent
	if len(got) != 4 {
		t.Fatalf("going live sent %v, want the 4 packets held", got)
	}
	// The keyframe, the frame with its timestamp, and a frame of two packets.
	first := got[0].ts
	want := []sentPkt{{0, first, true}, {1, first + 1, true}, {2, first + 2, false}, {3, first + 2, true}}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("going live sent %v, want %v", got, want)
		}
	}
	if int64(got[3].ts) >= now {
		t.Errorf("what was held went out timed at %d, after going live at %d", got[3].ts, now)
	}

	sb := &standby{}
	sb.keepLocked(h264Key(1, 3000), capture.CodecH264, 45)
	sb.keepLocked(h264P(2, 6000), capture.CodecH264, 45)
	sb.keepLocked(h264Key(3, 6000), capture.CodecH264, 45)
	if len(sb.kept) != 1 || sb.frames != 1 {
		t.Fatalf("standby: kept %d packets of %d frames after a keyframe with the timestamp of the frame before, want the keyframe alone", len(sb.kept), sb.frames)
	}
}
