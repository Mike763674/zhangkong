//go:build windows

package host

import (
	"encoding/binary"
	"fmt"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"

	"palmdesk/internal/capture"
	"palmdesk/internal/win"
)

// encKind says what an encoder is for.
type encKind int

const (
	// kindNormal is what a phone watches: keyframes only when needed.
	kindNormal encKind = iota
	// kindStandby runs while nobody watches (a phone connecting, in the
	// background, or just gone): a keyframe every half second, so a picture
	// can be sent the moment the phone is ready.
	kindStandby
)

const (
	standbyKeyEvery = 0.5              // seconds between a standby encoder's keyframes
	standbyFor      = 10 * time.Minute // how long a standby encoder outlives its session
	maxHeldBytes    = 3 << 20

	// keyComingFor: an encoder that started less than this long ago and has
	// not sent a picture yet is about to send its first, a keyframe (it takes
	// 0.3-0.5 s).
	keyComingFor = time.Second
	// shedAfter: sending this far behind its pace as a frame begins, the line
	// does not take the picture (see shedLocked). Not less: over a relay that
	// carries 2-3 Mbit/s a keyframe of 300 KB alone puts sending 0.5-0.9 s
	// behind, and cutting what follows it for another keyframe would go on
	// for ever.
	shedAfter = time.Second
	// rekeyAfter: a keyframe the stream waits for that has not come this long
	// after it was asked for is asked for again (the encoder for it did not
	// start, or broke off), by a timer (see rekey): a still screen sends no
	// packet that would show it.
	rekeyAfter = 2 * time.Second
	// keyWaitFor: an encoder started for that keyframe has this long to send
	// it before it is replaced (see askKeyLocked). Most take 0.3-0.5 s, but
	// one may take seconds (NVENC set up for the first time, a busy GPU):
	// replaced every rekeyAfter, none would ever send it.
	keyWaitFor = 4 * time.Second
)

// heldFramesFor is how many frames are held for a phone that is not ready
// yet, from an encoder making up to fps a second: as many as come between a
// standby encoder's keyframes (30 at 60 a second, 60 at 120), and some more
// for one that comes late. Past that, the wait for the next keyframe is
// taken to be too long (see holdLocked).
func heldFramesFor(fps int) int {
	if fps <= 0 {
		fps = 60
	}
	return int(math.Ceil(standbyKeyEvery*float64(fps))) + 15
}

// heldPkt is an RTP packet held until the phone can take it.
type heldPkt struct {
	data   []byte
	at     time.Time
	marker bool
	key    bool
	codec  string // capture.CodecH264 or CodecH265
}

func rtpTS(b []byte) uint32 { return binary.BigEndian.Uint32(b[4:8]) }

// beginsFrame reports whether an encoder's packet p begins a frame of its
// own after prev, the packet it sent before: prev ended its frame (the RTP
// marker), or p has another timestamp (the end of prev's frame was lost on
// the way from FFmpeg). Not the timestamp alone: FFmpeg may give two frames
// in a row the same one (ddagrab times a picture by when it began to wait
// for it, rounded to 1/FPS, and the frames keep those times), and the phone
// may take two frames with one timestamp for one.
func beginsFrame(prev, p []byte) bool {
	return prev[1]&0x80 != 0 || rtpTS(prev) != rtpTS(p)
}

func toHeld(codec string, pk capture.Packet) heldPkt {
	return heldPkt{data: pk.Data, at: pk.At, marker: pk.Data[1]&0x80 != 0, key: capture.KeyframeStart(codec, capture.Payload(pk.Data)), codec: codec}
}

type encSlot struct {
	enc   *capture.Encoder
	gen   int
	kind  encKind
	codec string
	fps   int       // the most frames a second it makes (see heldFramesFor)
	at    time.Time // when it joined the stream
	seen  bool      // has sent a packet
	bytes int       // of the frame coming in
}

// stream turns encoder output into the session's video track.
//
// It can hold the picture back (while the phone connects, or while the app
// is in the background), keeping what was encoded since the latest keyframe
// so the phone gets a picture the moment it is ready instead of waiting for
// an encoder to start. And it swaps encoders without a gap: a new encoder
// runs alongside and takes over at its first keyframe.
type stream struct {
	mu sync.Mutex
	// The video track for each codec the phone took; the sender has the
	// one for bound, and replace hands it another when an encoder of the
	// other codec takes over (at a keyframe, so the phone's decoder can
	// switch with it).
	tracks  map[string]*webrtc.TrackLocalStaticRTP
	bound   string
	replace func(*webrtc.TrackLocalStaticRTP) error
	t0      time.Time
	start   func(kind encKind) (*capture.Encoder, error) // a new encoder for the session's display
	logf    func(format string, args ...any)
	first   func(cached bool)   // the first picture went out
	tap     func(p *rtp.Packet) // sees every packet sent (self-test)

	active, cand *encSlot
	gen          int
	starting     int // encoders being started (see run)
	live         bool
	closed       bool
	midFrame     bool // the last packet sent did not end its frame
	switchAt     bool // the candidate takes over when the current frame is out

	// needKey: what the encoders send next builds on pictures the phone did
	// not get (going live with nothing held, or frames cut because the line
	// fell behind): nothing goes out, and no sequence number is spent, until
	// a keyframe begins. keyAsked is when an encoder was last asked for one;
	// keyTimer asks again while none comes (see rekey). keyDrain: frames were
	// cut, and none is asked for until the line has taken what was left
	// (see drained): it would only wait behind that. restartDue: an encoder
	// was asked for meanwhile (for new settings, or a keyframe: see
	// restart), which starts then; till then no keyframe ends the wait, as
	// the encoders that would send it are about to be replaced. It goes with
	// keyDrain: what ends that (drained, hold, idle) takes it along.
	needKey    bool
	keyDrain   bool
	restartDue bool
	keyAsked   time.Time
	keyTimer   *time.Timer

	// Frames cut because sending fell behind (see shedLocked): how many
	// times; the count the last receiver report looked at saw, when that
	// was, and since when the reports have found sending behind without a
	// break (see behind); the log's last word on it.
	cuts        int64
	cutsSeen    int64
	behindLook  time.Time
	behindSince time.Time
	cutSaid     time.Time
	cutsUnsaid  int

	held       []heldPkt // since the latest keyframe, while not live
	heldFrames int
	heldBytes  int
	candHeld   []heldPkt

	// The next sequence number; the latest timestamp given; the frame being
	// sent: the encoder it is from, FFmpeg's timestamp for it and the
	// stream's (see writeLocked).
	seq      uint16
	lastTS   int64
	frameGen int
	frameFF  uint32
	frameTS  int64

	frames, bytes int64
	lastKey       time.Time
	lastWrite     time.Time // when the last packet was handed on
	sentFirst     bool

	// What goes out passes through the pacer, made with the first packet.
	pace    *pacer
	bitrate int     // the ceiling the pace follows
	gentle  bool    // the picture goes straight over the internet (see paceFor)
	twice   bool    // every packet goes out twice (see pacer.setTwice)
	drop    float64 // for tests (see pacer.setDrop)
	packets int64   // packets handed to the pacer
	nacked  int64   // packets the phone asked for again

	// playoutID is the RTP header extension the phone agreed to read the
	// playout delay from (0: none): every packet then says "show at once".
	playoutID uint8

	// The highest sequence number the phone reported having.
	phoneSeq      uint16
	phoneSeqKnown bool

	// nudge has the screen composed again after each frame (nil: never).
	nudge *nudger

	// Encoders that broke off (see retryAfter): how many in a row, when the
	// latest; broke hears of each one before the next encoder starts.
	fails    int
	lastFail time.Time
	broke    func()
}

// How long after an encoder broke off the next one starts: at once the
// first time, then after growing pauses, so that a screen that stays
// unreadable is not tried several times a second for long. Desktop
// Duplication breaks off whenever the display is set up anew under it (and
// keeps doing so for about two seconds after the driver was reloaded for a
// size it did not know); the phone has no picture until an encoder runs
// again, so every 100 ms counts.
var retryAfter = [...]time.Duration{0, 150 * time.Millisecond, 400 * time.Millisecond, time.Second}

// retryForget: an encoder that breaks off this long after the last one
// did is the first again.
const retryForget = 15 * time.Second

// firstLines is the start of a long message (FFmpeg's reasons for exiting
// run to ten lines; the first says what happened).
func firstLines(s string, n int) string {
	lines := strings.Split(strings.TrimSpace(s), "\n")
	if len(lines) > n {
		lines = lines[:n]
	}
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return strings.Join(lines, " / ")
}

// setBitrate tells the stream the picture's ceiling, for pacing.
func (st *stream) setBitrate(bitrate int) {
	st.mu.Lock()
	st.bitrate = bitrate
	pc := st.pace
	st.mu.Unlock()
	if pc != nil {
		pc.setBitrate(bitrate)
	}
}

// setGentle tells the stream whether the picture goes straight over the
// internet, for pacing (see paceFor).
func (st *stream) setGentle(on bool) {
	st.mu.Lock()
	st.gentle = on
	pc := st.pace
	st.mu.Unlock()
	if pc != nil {
		pc.setGentle(on)
	}
}

// setTwice has every packet go out twice (see pacer.setTwice).
func (st *stream) setTwice(on bool) {
	st.mu.Lock()
	st.twice = on
	pc := st.pace
	st.mu.Unlock()
	if pc != nil {
		pc.setTwice(on)
	}
}

// setDrop throws a share of the packets away, for tests (see pacer.setDrop).
func (st *stream) setDrop(share float64) {
	st.mu.Lock()
	st.drop = share
	pc := st.pace
	st.mu.Unlock()
	if pc != nil {
		pc.setDrop(share)
	}
}

// noteNacks hears that the phone asked for n packets again.
func (st *stream) noteNacks(n int) {
	st.mu.Lock()
	st.nacked += int64(n)
	st.mu.Unlock()
}

// lost reports the packets handed over for sending so far and how many of
// them the phone asked for again.
func (st *stream) lost() (packets, nacked int64) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.packets, st.nacked
}

// setPlayout has every packet carry the playout-delay extension under id,
// asking for no delay: the phone shows each frame the moment it has it
// instead of holding frames back to even out the network.
func (st *stream) setPlayout(id uint8) {
	st.mu.Lock()
	st.playoutID = id
	st.mu.Unlock()
}

// notePhoneSeq hears the highest sequence number the phone has received
// (its receiver reports say).
func (st *stream) notePhoneSeq(seq uint16) {
	st.mu.Lock()
	st.phoneSeq, st.phoneSeqKnown = seq, true
	st.mu.Unlock()
}

// phoneHasNewest reports whether the phone's latest report shows it has the
// last packet sent, and with it the latest picture (not so while what is
// sent waits for a keyframe: the pictures since were not sent).
func (st *stream) phoneHasNewest() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return !st.needKey && st.phoneSeqKnown && st.phoneSeq == st.seq-1
}

// running reports whether an encoder runs, or is being started.
func (st *stream) running() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.active != nil || st.cand != nil || st.starting > 0
}

// keyComing reports whether a keyframe is on its way, from an encoder that
// started less than keyComingFor ago (see keyComingLocked).
func (st *stream) keyComing() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.keyComingLocked(keyComingFor)
}

// keyComingLocked reports whether a keyframe is on its way without asking
// for one: an encoder is being started, a candidate has its keyframe in
// hand, an encoder that started less than within ago has not sent its
// first picture yet (which is a keyframe), or the stream asks for one
// itself once the line has taken what was left after frames were cut
// (keyDrain: one asked for before would wait behind that).
func (st *stream) keyComingLocked(within time.Duration) bool {
	if st.starting > 0 || st.keyDrain {
		return true
	}
	if c := st.cand; c != nil {
		return len(st.candHeld) > 0 || time.Since(c.at) < within
	}
	a := st.active
	return a != nil && !a.seen && time.Since(a.at) < within
}

// behind looks, at a receiver report, at how far behind its pace sending is
// (see pacer.late). It reports that, and since when the looks have found it
// behind without a break: more than behindSome, or frames cut since the look
// before (zero: this look did not). A time, not a count of looks, so that
// reports coming close together do not add up to more than they saw; and a
// report less than behindLookGap after the one looked at last (another
// block of the same report) gets what that one found.
func (st *stream) behind(now time.Time) (late time.Duration, since time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.pace != nil {
		late = st.pace.late()
	}
	if !st.behindLook.IsZero() && now.Sub(st.behindLook) < behindLookGap {
		return late, st.behindSince
	}
	st.behindLook = now
	if late > behindSome || st.cuts != st.cutsSeen {
		if st.behindSince.IsZero() {
			st.behindSince = now
		}
	} else {
		st.behindSince = time.Time{}
	}
	st.cutsSeen = st.cuts
	return late, st.behindSince
}

// idleFor is how long ago the last packet went out.
func (st *stream) idleFor() time.Duration {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.lastWrite.IsZero() {
		return time.Hour
	}
	return time.Since(st.lastWrite)
}

// setTrack gives the stream the sender's track, for codec.
func (st *stream) setTrack(codec string, t *webrtc.TrackLocalStaticRTP) {
	st.mu.Lock()
	st.tracks = map[string]*webrtc.TrackLocalStaticRTP{codec: t}
	st.bound = codec
	st.mu.Unlock()
}

// addTrack makes another codec's track available; replace hands the
// sender a track.
func (st *stream) addTrack(codec string, t *webrtc.TrackLocalStaticRTP, replace func(*webrtc.TrackLocalStaticRTP) error) {
	st.mu.Lock()
	if st.tracks == nil {
		st.tracks = map[string]*webrtc.TrackLocalStaticRTP{}
	}
	st.tracks[codec] = t
	st.replace = replace
	st.mu.Unlock()
}

// run starts an encoder of the given kind. It becomes the active one, or,
// when one is already running, takes over at its first keyframe.
func (st *stream) run(kind encKind) {
	st.mu.Lock()
	st.starting++
	st.mu.Unlock()
	enc, err := st.start(kind)
	st.mu.Lock()
	st.starting--
	if err != nil {
		// No encoder left (the last one may have broken off while this one
		// was starting, and left starting the next to it, see ended):
		// another is tried, as after one that broke off.
		again := st.noneLocked()
		var wait time.Duration
		if again {
			kind, wait = st.failedLocked(kind)
		}
		st.mu.Unlock()
		st.logf("encoder: %v", err)
		if again {
			go st.startAgain(kind, wait)
		}
		return
	}
	if st.closed {
		st.mu.Unlock()
		go enc.Stop()
		return
	}
	st.gen++
	s := &encSlot{enc: enc, gen: st.gen, kind: kind, codec: enc.Codec(), fps: enc.FPS(), at: time.Now()}
	var drop *encSlot
	if st.active == nil {
		st.active = s
		st.resetHeldLocked()
	} else {
		drop = st.cand
		st.cand = s
		st.candHeld = nil
		st.switchAt = false
	}
	st.mu.Unlock()
	if drop != nil {
		go drop.enc.Stop()
	}
	go func() {
		for pk := range enc.Packets() {
			st.packet(s, pk)
		}
		st.ended(s, enc.Err())
	}()
}

// adopt takes over the agent's standby encoder with the picture it kept.
func (st *stream) adopt(sb *standby) bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed || st.active != nil {
		return false
	}
	s := &encSlot{enc: sb.enc, gen: st.gen + 1, kind: kindStandby, codec: sb.enc.Codec(), fps: sb.enc.FPS(), at: time.Now()}
	kept, ok := sb.handOver(func(pk capture.Packet) { st.packet(s, pk) }, func(err error) { st.ended(s, err) })
	if !ok {
		return false
	}
	st.gen++
	st.active = s
	st.resetHeldLocked()
	for _, pk := range kept {
		if len(pk.Data) >= 12 {
			s.seen = true
			st.holdLocked(toHeld(s.codec, pk))
		}
	}
	return true
}

func (st *stream) packet(s *encSlot, pk capture.Packet) {
	if len(pk.Data) < 12 {
		return
	}
	h := toHeld(s.codec, pk)
	st.mu.Lock()
	defer st.mu.Unlock()
	if st.closed {
		return
	}
	if !s.seen && (s == st.active || s == st.cand) {
		s.seen = true
		noteCaptureWorks(s.enc)
	}
	switch s {
	case st.active:
		if !st.live {
			st.holdLocked(h)
			return
		}
		st.writeLocked(s.gen, h, 0)
		s.bytes += len(h.data)
		if h.marker {
			// A frame is out: the screen is composed once more, so that
			// what it showed last comes out as well (see nudger).
			st.nudge.frame(s.bytes, time.Now())
			s.bytes = 0
		}
		if h.marker && st.switchAt {
			st.switchLocked()
		}
	case st.cand:
		if len(st.candHeld) == 0 && !h.key {
			return // it starts at its first keyframe
		}
		st.candHeld = append(st.candHeld, h)
		if st.switchAt {
			return
		}
		if st.active == nil || !st.live || !st.midFrame {
			st.switchLocked()
		} else {
			st.switchAt = true
		}
	}
}

// switchLocked hands over from the active encoder to the candidate.
func (st *stream) switchLocked() {
	old := st.active
	st.active, st.cand = st.cand, nil
	st.switchAt = false
	st.nudge.reset()
	if st.live {
		st.nudge.start() // the new encoder's first picture may be one behind, too
	}
	held := st.candHeld
	st.candHeld = nil
	if st.live {
		for _, h := range held {
			st.writeLocked(st.active.gen, h, 0)
		}
	} else {
		st.resetHeldLocked()
		for _, h := range held {
			st.holdLocked(h)
		}
	}
	if old != nil {
		go old.enc.Stop()
	}
}

func (st *stream) resetHeldLocked() {
	st.held = nil
	st.heldFrames, st.heldBytes = 0, 0
}

// holdLocked keeps a packet for later: everything from the latest keyframe.
func (st *stream) holdLocked(h heldPkt) {
	if h.key && (len(st.held) == 0 || beginsFrame(st.held[len(st.held)-1].data, h.data)) {
		st.resetHeldLocked()
	}
	if len(st.held) == 0 && !h.key {
		return // nothing to start a picture from until the next keyframe
	}
	st.held = append(st.held, h)
	st.heldBytes += len(h.data)
	if h.marker {
		st.heldFrames++
	}
	most := heldFramesFor(0)
	if st.active != nil {
		most = heldFramesFor(st.active.fps)
	}
	if st.heldFrames > most || st.heldBytes > maxHeldBytes {
		// Too long a wait for this encoder's next keyframe: hand over to one
		// that makes them often.
		st.resetHeldLocked()
		if st.active != nil && st.active.kind != kindStandby && (st.cand == nil || st.cand.kind != kindStandby) {
			go st.run(kindStandby)
		}
	}
}

// writeLocked sends a packet, renumbered so the stream runs on smoothly
// across encoders, and timed by the clock it arrived by (or at ts).
func (st *stream) writeLocked(gen int, h heldPkt, ts int64) {
	cached := ts > 0
	var p rtp.Packet
	if p.Unmarshal(h.data) != nil {
		return
	}
	if h.codec != "" && h.codec != st.bound && st.tracks != nil && (st.tracks[h.codec] == nil || st.replace == nil) {
		// The phone did not take this codec (a session that began with
		// H.265 because the phone took it before, or a picture kept in it):
		// nothing of it goes out, and no sequence number is spent on it.
		return
	}
	if !st.midFrame && !cached && st.pace != nil {
		st.shedLocked(h.key) // a frame begins
	}
	if st.needKey {
		if !h.key || st.restartDue {
			// It builds on pictures the phone did not get, or (a restart
			// waits for the line: see restartDue) it comes from an encoder
			// about to be replaced: nothing of it goes out, and no sequence
			// number is spent on it.
			return
		}
		st.needKey, st.keyDrain = false, false
	}
	// A frame begins after one that ended (see midFrame), with another
	// encoder, or at another of FFmpeg's timestamps (see beginsFrame), at a
	// time later than the frame before; its packets all have that time.
	if !st.midFrame || gen != st.frameGen || p.Timestamp != st.frameFF {
		st.frameGen, st.frameFF = gen, p.Timestamp
		if ts <= 0 {
			ts = h.at.Sub(st.t0).Microseconds() * 9 / 100 // 90 kHz
		}
		if ts <= st.lastTS {
			ts = st.lastTS + 1
		}
		st.lastTS, st.frameTS = ts, ts
	}
	p.Timestamp = uint32(st.frameTS)
	p.SequenceNumber = st.seq
	st.seq++
	p.Header.Extension = false
	p.Header.Extensions = nil
	if st.tap != nil {
		st.tap(&p)
	}
	var before func() error
	if h.codec != "" && h.codec != st.bound && st.tracks != nil {
		// An encoder of the other codec took over (always at a keyframe):
		// the sender gets that codec's track first, in step with the
		// packets on their way out.
		t := st.tracks[h.codec]
		replace, codec, logf := st.replace, h.codec, st.logf
		before = func() error {
			if err := replace(t); err != nil {
				return err
			}
			logf("video: now %s", strings.ToUpper(codec))
			return nil
		}
		st.bound = h.codec
	}
	if st.playoutID != 0 {
		// Minimum and maximum playout delay 0 (12 bits each).
		_ = p.Header.SetExtension(st.playoutID, []byte{0, 0, 0})
	}
	if st.pace == nil {
		st.pace = newPacer(st.bitrate, st.gentle, st.logf)
		st.pace.setTwice(st.twice)
		st.pace.setDrop(st.drop)
	}
	st.packets++
	st.pace.push(paced{track: st.tracks[st.bound], pkt: p, before: before, key: h.key})
	st.lastWrite = time.Now()
	st.midFrame = !h.marker
	if h.key {
		st.lastKey = time.Now()
	}
	if h.marker {
		st.frames++
	}
	st.bytes += int64(len(p.Payload))
	if !st.sentFirst {
		st.sentFirst = true
		if st.first != nil {
			go st.first(cached)
		}
	}
}

// shedLocked looks, as a frame begins, at how far behind its pace sending
// is (see pacer.late). More than shedAfter, and the line does not take the
// picture (a full TCP connection to the relay): what has not begun to go
// out is cut, and the picture goes on from a keyframe, asked for once the
// line has taken what is left (drained, however long that takes: see
// keyDrain; an encoder asked for meanwhile, for a lower ceiling say, starts
// then too: see restart), so that what the phone is shown is never long
// past. key: the frame beginning is a keyframe, which goes out next.
func (st *stream) shedLocked(key bool) {
	if st.needKey {
		return // cut already, waiting for the keyframe
	}
	late := st.pace.late()
	if late <= shedAfter {
		return
	}
	n, bytes, frames, keyWaits := st.pace.cut()
	if keyWaits || (n == 0 && key) {
		return // a keyframe is on its way out, or begins now: the picture starts afresh with it
	}
	// What was cut was numbered last: its numbers are used again, and the
	// phone sees no gap.
	st.seq -= uint16(n)
	st.packets -= int64(n)
	st.bytes -= int64(bytes)
	st.frames -= int64(frames)
	st.cuts++
	if !key {
		st.waitKeyLocked(true)
		st.pace.whenEmpty(st.drained)
	}
	if time.Since(st.cutSaid) < 10*time.Second {
		st.cutsUnsaid++
		return
	}
	more := ""
	if st.cutsUnsaid > 0 {
		more = fmt.Sprintf(" (and %d more times since the last such line)", st.cutsUnsaid)
	}
	st.cutSaid, st.cutsUnsaid = time.Now(), 0
	st.logf("video: sending fell %d ms behind: %d pictures (%d KB) not sent, going on from a keyframe%s", late.Milliseconds(), frames, bytes>>10, more)
}

// drained hears that the line took what was left after frames were cut: a
// keyframe now has the picture go on (unless the wait for one ended
// meanwhile: one came, or the picture is held). An encoder asked for
// meanwhile (restartDue) starts now, though one may be on its way (see
// keyComingLocked): that one was started with the settings of before.
func (st *stream) drained() {
	st.mu.Lock()
	if !st.keyDrain {
		st.mu.Unlock()
		return
	}
	due := st.restartDue
	st.keyDrain, st.restartDue = false, false
	switch {
	case !st.needKey || st.closed:
		due = false
	case due:
		st.keyAsked = time.Now() // (for rekey, as askKeyLocked)
		go st.restart()
	default:
		st.askKeyLocked()
	}
	st.mu.Unlock()
	if due {
		st.logf("video: the line took what was left after the cut: the new encoder put off till then starts now")
	}
}

// askKeyLocked has an encoder started for a keyframe, unless one is on its
// way already (see keyComingLocked): one being started, or one started
// less than keyWaitFor ago that has not sent its first picture yet, is left
// to send it.
func (st *stream) askKeyLocked() {
	st.keyAsked = time.Now()
	if !st.keyComingLocked(keyWaitFor) {
		go st.restart()
	}
}

// waitKeyLocked has nothing more go out until a keyframe begins (see
// needKey), and has one asked for again while none comes (see rekey). The
// caller asks for the first one; with drain, drained does, once the line
// has taken what waits to go out (see keyDrain).
func (st *stream) waitKeyLocked(drain bool) {
	st.needKey, st.keyDrain = true, drain
	st.keyAsked = time.Now()
	if st.keyTimer == nil {
		st.keyTimer = time.AfterFunc(rekeyAfter, st.rekey)
	} else {
		st.keyTimer.Reset(rekeyAfter)
	}
}

// rekey asks again for the keyframe the stream waits for when none came
// rekeyAfter after it was last asked for, and keeps watching while it
// waits. While the line still takes what was left after frames were cut,
// none is asked for yet (drained asks once it has): on a slow line that
// may well take longer than rekeyAfter.
func (st *stream) rekey() {
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.needKey || st.closed || st.keyTimer == nil {
		return
	}
	if st.keyDrain {
		st.keyTimer.Reset(rekeyAfter)
		return
	}
	if d := time.Since(st.keyAsked); d < rekeyAfter {
		st.keyTimer.Reset(rekeyAfter - d) // asked for since (see drained)
		return
	}
	st.askKeyLocked()
	st.keyTimer.Reset(rekeyAfter)
}

// goLive starts sending: first what was held (at once, timed as now, so the
// phone shows it immediately), then everything as it comes. A standby
// encoder is replaced by a normal one.
func (st *stream) goLive() {
	st.mu.Lock()
	if st.closed || st.live {
		st.mu.Unlock()
		return
	}
	st.live = true
	st.midFrame = false
	hadHeld := len(st.held) > 0 && st.active != nil
	if hadHeld {
		// The frames held, told apart as writeLocked tells them (it begins
		// one with the first: see midFrame).
		frames := 0
		for i, h := range st.held {
			if i == 0 || beginsFrame(st.held[i-1].data, h.data) {
				frames++
			}
		}
		now := time.Since(st.t0).Microseconds() * 9 / 100
		base := now - int64(frames)
		if base <= st.lastTS {
			base = st.lastTS + 1
		}
		k := -1
		for i, h := range st.held {
			if i == 0 || beginsFrame(st.held[i-1].data, h.data) {
				k++
			}
			st.writeLocked(st.active.gen, h, base+int64(k))
		}
	}
	st.resetHeldLocked()
	need := st.wantLocked(kindNormal)
	if !hadHeld && st.active != nil && st.active.seen {
		// Nothing held means no keyframe in hand: what the running encoder
		// sends next builds on pictures the phone never got, and would show
		// it a mess. Nothing goes out until a keyframe does: a fresh
		// encoder's first (one that is already running has to be replaced
		// for it), or a standby encoder's next.
		st.waitKeyLocked(false)
		if st.cand == nil {
			need = true
		}
	}
	st.mu.Unlock()
	// What the phone is shown first may be a picture behind the screen.
	st.nudge.start()
	if need {
		go st.run(kindNormal)
	}
}

// hold stops sending and keeps the picture ready in an encoder of the given
// kind.
func (st *stream) hold(kind encKind) {
	st.mu.Lock()
	if st.closed {
		st.mu.Unlock()
		return
	}
	st.live = false
	st.midFrame = false
	// What is held begins with a keyframe anyway. An encoder asked for while
	// the line took what was left after frames were cut (see restartDue)
	// starts now, of the kind held, as restart would start it now: one of
	// that kind may run already, but with the settings of before.
	due := st.restartDue
	st.needKey, st.keyDrain, st.restartDue = false, false, false
	st.resetHeldLocked()
	need := st.wantLocked(kind) || due
	st.mu.Unlock()
	st.nudge.pause()
	if need {
		go st.run(kind)
	}
}

// wantLocked reports whether an encoder of the given kind must be started:
// neither the active one nor a waiting candidate is of that kind.
func (st *stream) wantLocked(kind encKind) bool {
	if st.cand != nil {
		return st.cand.kind != kind
	}
	return st.active == nil || st.active.kind != kind
}

// restart replaces the encoder (for a keyframe now, or new settings)
// without a gap in the picture. While the line still takes what was left
// after frames were cut (keyDrain), the new encoder starts only once it has
// (see restartDue, drained), with the settings of then. Started before, its
// keyframe would wait behind what was left and be old by the time it went
// out; and the frames after it, which cannot be cut while a keyframe waits
// (see pacer.cut), would be cut once it was out, for yet another keyframe.
// At any other time the new encoder starts at once.
func (st *stream) restart() {
	st.mu.Lock()
	if st.keyDrain && !st.closed {
		st.restartDue = true
		st.mu.Unlock()
		return
	}
	kind := kindNormal
	if !st.live {
		kind = kindStandby
	}
	closed := st.closed
	st.mu.Unlock()
	if !closed {
		st.run(kind)
	}
}

// idle stops all encoders; the stream can start again.
func (st *stream) idle() {
	st.mu.Lock()
	a, c := st.active, st.cand
	st.active, st.cand = nil, nil
	st.candHeld = nil
	st.switchAt = false
	st.midFrame = false
	// The next encoder begins with a keyframe, and has the settings of when
	// it starts: none waits for the line any more (see restartDue).
	st.needKey, st.keyDrain, st.restartDue = false, false, false
	st.resetHeldLocked()
	st.mu.Unlock()
	st.nudge.reset()
	if a != nil {
		a.enc.Stop()
	}
	if c != nil {
		c.enc.Stop()
	}
}

// stop ends the stream for good.
func (st *stream) stop() {
	st.mu.Lock()
	st.closed = true
	pc := st.pace
	if st.keyTimer != nil {
		st.keyTimer.Stop()
	}
	st.mu.Unlock()
	st.nudge.pause()
	st.idle()
	if pc != nil {
		pc.stop()
	}
}

func (st *stream) ended(s *encSlot, err error) {
	st.mu.Lock()
	seen := s.seen
	st.mu.Unlock()
	noteCaptureEnd(s.enc, seen, err, st.logf)
	st.mu.Lock()
	ours := false
	switch s {
	case st.active:
		st.active = nil
		st.midFrame = false
		st.switchAt = false
		if st.cand != nil && len(st.candHeld) > 0 {
			st.switchLocked()
		}
		ours = true
	case st.cand:
		st.cand = nil
		st.candHeld = nil
		st.switchAt = false
		ours = true
	}
	// The last encoder broke off: another one starts. That may be the
	// candidate as well as the active one: when the screen cannot be read
	// both stop at once, in either order. (One being started takes its
	// place; when that one does not start, run tries another.)
	again := ours && err != nil && st.noneLocked()
	kind := s.kind
	var wait time.Duration
	if again {
		kind, wait = st.failedLocked(kind)
	}
	st.mu.Unlock()
	if err != nil && !st.isClosed() {
		st.logf("encoder stopped: %s", firstLines(err.Error(), 2))
	}
	if again {
		st.startAgain(kind, wait)
	}
}

// noneLocked reports whether the stream goes on with no encoder running or
// being started.
func (st *stream) noneLocked() bool {
	return !st.closed && st.active == nil && st.cand == nil && st.starting == 0
}

// failedLocked notes that an encoder broke off or did not start and none is
// left. It reports the kind of the next one (a normal one while the phone
// watches: the last to go may have been a standby encoder on its way out)
// and how long to wait before starting it (see retryAfter).
func (st *stream) failedLocked(kind encKind) (encKind, time.Duration) {
	if st.live {
		kind = kindNormal
	}
	if time.Since(st.lastFail) > retryForget {
		st.fails = 0
	}
	wait := retryAfter[min(st.fails, len(retryAfter)-1)]
	st.fails++
	st.lastFail = time.Now()
	return kind, wait
}

// startAgain starts an encoder of the kind after wait (see failedLocked),
// unless by then one runs or is being started (when that one does not
// start, run tries again). The session hears of it first (see broke).
func (st *stream) startAgain(kind encKind, wait time.Duration) {
	st.mu.Lock()
	broke := st.broke
	st.mu.Unlock()
	if broke != nil {
		broke()
	}
	time.Sleep(wait)
	st.mu.Lock()
	still := st.noneLocked()
	st.mu.Unlock()
	if still {
		st.run(kind)
	}
}

func (st *stream) isClosed() bool {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.closed
}

func (st *stream) stats() (frames, bytes int64, lastKey time.Time) {
	st.mu.Lock()
	defer st.mu.Unlock()
	return st.frames, st.bytes, st.lastKey
}

// sent reports the pictures and bytes sent so far, and how far behind the
// pacer got at most since the last call (see pacer.takeWorst).
func (st *stream) sent() (frames, bytes int64, behind time.Duration) {
	st.mu.Lock()
	frames, bytes, pc := st.frames, st.bytes, st.pace
	st.mu.Unlock()
	if pc != nil {
		behind = pc.takeWorst()
	}
	return frames, bytes, behind
}

// --- The agent's standby encoder, kept after a phone goes away.

// standby is an encoder left running on the phone's display after a session
// ends, so the phone coming back sees the picture at once. It keeps what it
// encoded since its latest keyframe until a session takes it over.
type standby struct {
	enc   *capture.Encoder
	mon   uintptr
	timer *time.Timer

	mu     sync.Mutex
	kept   []capture.Packet
	frames int
	feed   func(capture.Packet)
	ended  func(error)
	taken  bool
	dead   bool // its encoder ended before a session took it (see over)
}

func (sb *standby) read() {
	seen := false
	defer func() { noteCaptureEnd(sb.enc, seen, sb.enc.Err(), nil) }()
	codec, most := sb.enc.Codec(), heldFramesFor(sb.enc.FPS())
	for pk := range sb.enc.Packets() {
		if len(pk.Data) < 12 {
			continue
		}
		if !seen {
			seen = true
			noteCaptureWorks(sb.enc)
		}
		sb.mu.Lock()
		if feed := sb.feed; feed != nil {
			sb.mu.Unlock()
			feed(pk)
			continue
		}
		sb.keepLocked(pk, codec, most)
		sb.mu.Unlock()
	}
	sb.over(sb.enc.Err())
}

// over hears that the encoder ended (err: why). A session that took it over
// hears it as of its own encoder (and starts another); until one has, none
// takes it any more (see handOver): nothing would tell that session it
// ended, and it would wait for its pictures for ever.
func (sb *standby) over(err error) {
	sb.mu.Lock()
	ended := sb.ended
	if ended == nil {
		sb.dead = true
	}
	sb.mu.Unlock()
	if ended != nil {
		ended(err)
	}
}

// keepLocked keeps a packet of an encoder that writes codec (H.264 or H.265,
// whose keyframes look different), as a stream keeps the picture for later
// (holdLocked): everything from the latest keyframe, as long as that is at
// most most frames.
func (sb *standby) keepLocked(pk capture.Packet, codec string, most int) {
	key := capture.KeyframeStart(codec, capture.Payload(pk.Data))
	if key && (len(sb.kept) == 0 || beginsFrame(sb.kept[len(sb.kept)-1].Data, pk.Data)) {
		sb.kept, sb.frames = nil, 0
	}
	if len(sb.kept) == 0 && !key {
		return // nothing to start a picture from until the next keyframe
	}
	sb.kept = append(sb.kept, pk)
	if pk.Data[1]&0x80 != 0 {
		sb.frames++
	}
	if sb.frames > most {
		sb.kept, sb.frames = nil, 0
	}
}

// handOver gives the encoder to a session: what it kept, every later packet
// to feed, and ended when it ends. Not one that was taken already, or whose
// encoder ended (see over).
func (sb *standby) handOver(feed func(capture.Packet), ended func(error)) ([]capture.Packet, bool) {
	sb.mu.Lock()
	defer sb.mu.Unlock()
	if sb.taken || sb.dead {
		return nil, false
	}
	sb.taken = true
	sb.feed, sb.ended = feed, ended
	kept := sb.kept
	sb.kept = nil
	return kept, true
}

// stop ends a standby encoder no session took.
func (sb *standby) stop() {
	sb.timer.Stop()
	sb.mu.Lock()
	taken := sb.taken
	sb.taken = true
	sb.mu.Unlock()
	if !taken {
		sb.enc.Stop()
	}
}

// startStandby keeps an encoder running on the display a session just left,
// as long as the display is kept: in the codec that session used, which is
// what its phone will take when it comes back (a session that cannot take
// it does not send what it kept, and has its own encoder a moment later).
func (a *Agent) startStandby(mon win.Monitor, bitrate int, high bool, codec string, steady bool, hz int) {
	a.dmu.Lock()
	l := a.lease
	ok := l != nil && !l.inUse && l.mon.Handle == mon.Handle
	a.dmu.Unlock()
	if !ok {
		return
	}
	o := EncoderOptions(a.St.Cfg, mon.Handle)
	o.Bitrate, o.KeyEvery, o.High, o.Codec, o.Steady = bitrate, standbyKeyEvery, high, codec, steady
	if hz > 60 {
		o.FPS, o.GOP = hz, 5*hz
	}
	enc, err := capture.Start(o)
	if err != nil {
		a.Log.Printf("standby encoder: %v", err)
		return
	}
	sb := &standby{enc: enc, mon: mon.Handle}
	sb.timer = time.AfterFunc(standbyFor, func() { a.dropStandby(sb) })
	a.dmu.Lock()
	old := a.standby
	a.standby = sb
	a.dmu.Unlock()
	if old != nil {
		old.stop()
	}
	go sb.read()
}

// takeStandby hands the standby encoder for this display to a session.
func (a *Agent) takeStandby(mon uintptr) *standby {
	a.dmu.Lock()
	sb := a.standby
	a.standby = nil
	a.dmu.Unlock()
	if sb == nil {
		return nil
	}
	sb.timer.Stop()
	if sb.mon != mon {
		sb.stop()
		return nil
	}
	return sb
}

// dropStandby stops the standby encoder (when it is the given one, or any
// when sb is nil).
func (a *Agent) dropStandby(sb *standby) {
	a.dmu.Lock()
	cur := a.standby
	if cur != nil && (sb == nil || cur == sb) {
		a.standby = nil
	} else {
		cur = nil
	}
	a.dmu.Unlock()
	if cur != nil {
		cur.stop()
	}
}
