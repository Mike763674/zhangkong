//go:build windows

package host

import (
	"math"
	"math/rand"
	"sync"
	"sync/atomic"
	"time"

	"github.com/pion/rtp"
	"github.com/pion/webrtc/v4"
)

// pacer sends the stream's packets to the phone at a bounded rate.
//
// A key frame is 170-380 KB, and going live sends everything held since the
// last one: written straight to the socket, that is hundreds of packets in
// a millisecond or two. The home line's upload shaper and Wi-Fi queues drop
// such bursts, and the log showed it: phones reporting 10-90% loss within
// seconds of connecting, which then cut the picture's bitrate ceiling.
// Through the pacer an ordinary frame still goes out at once (paceBurst);
// only what is bigger is spread, at paceFactor times the ceiling, so a
// 300 KB key frame takes about 25 ms on the local network and 60 ms at a
// 16 Mbit/s ceiling.
//
// It also guards the stream's tail. Frames come only when the screen
// changes, so after the last packet of a change there may be none for
// minutes, and a phone that lost that last packet would not know (it sees a
// gap only when a later packet arrives): the last packet goes out again
// shortly after the stream falls silent. A phone that has it drops the copy.
//
// And it tells when the line does not take what is sent. Over the relay the
// packets go into a TCP connection, whose writes wait while it is full:
// nothing is lost, so the phone's reports show no loss however little gets
// through, and what waits piles up here (seconds of it, while the screen
// keeps changing). Every packet is due when the pace would have it out;
// how long ago the oldest one still waiting was due (late) is how far
// behind sending is, which pacing alone never makes it. The stream cuts
// what has not begun to go out when that gets too long (cut, see
// stream.shedLocked), and the session lowers the relay's ceiling for it
// (Session.behindJudgeLocked).
type pacer struct {
	mu      sync.Mutex
	q       []paced
	queued  int              // bytes waiting
	rate    float64          // bytes per second
	bitrate int              // the ceiling the rate follows
	gentle  bool             // over the internet: see paceFor
	twice   bool             // every packet goes out a second time (see setTwice)
	drop    float64          // for tests: this share of what is sent is thrown away instead (see setDrop)
	copies  int64            // second copies sent
	wrote   func(seq uint16) // for tests: hears every packet that goes out
	wake    chan struct{}
	quit    chan struct{}
	once    sync.Once
	logf    func(string, ...any)

	worst float64 // seconds the newest packet had to wait at most (what was queued, at the pace), since takeWorst

	lastDue time.Time    // when the newest packet is due (see late)
	sending atomic.Int64 // when the packet being written now was due (see noteSending; 0: none)
	onEmpty func()       // runs once the next time nothing waits (see whenEmpty)
	carry   func() error // the before of a packet that was cut, to run ahead of the next one sent

	last     paced // the last packet sent
	lastAt   time.Time
	haveLast bool
	tails    int // times it was sent again since
	resent   int // tail packets sent again, in all
	warned   bool
}

// paced is one packet for a track; before, when set, runs first (it hands
// the sender another codec's track, in step with the packets).
type paced struct {
	track  *webrtc.TrackLocalStaticRTP
	pkt    rtp.Packet
	before func() error
	key    bool      // it begins a key frame
	due    time.Time // when the pace would have it out (set by push)
}

const (
	paceBurst    = 24 << 10      // bytes that go out at once
	paceFactor   = 2.5           // times the bitrate ceiling
	paceGentle   = 1.25          // the same over the internet
	paceFloor    = 8_000_000 / 8 // slowest pace, bytes per second
	paceMaxQueue = 8 << 20       // more than this waiting goes out unpaced rather than wait longer
	tailFirst    = 60 * time.Millisecond
	tailSecond   = 250 * time.Millisecond

	// paceCatchUp: while packets wait, at most this much of the pace is paid
	// out at once, however long the last writes took. A timer that fires
	// late is made up for in full; writes that waited for a full TCP
	// connection are not, so that what waits stays here, where it can be cut
	// (see cut), instead of being taken out in one batch that must then be
	// written whatever it costs.
	paceCatchUp = 50 * time.Millisecond
)

// paceFor is the pace for a bitrate ceiling, in bytes per second. gentle:
// the picture goes straight over the internet, where what is over the
// line's rate is dropped (see steadyFor): little above the ceiling, which
// the pictures keep to there.
func paceFor(bitrate int, gentle bool) float64 {
	f := paceFactor
	if gentle {
		f = paceGentle
	}
	return math.Max(f*float64(bitrate)/8, paceFloor)
}

func newPacer(bitrate int, gentle bool, logf func(string, ...any)) *pacer {
	pc := &pacer{rate: paceFor(bitrate, gentle), bitrate: bitrate, gentle: gentle, wake: make(chan struct{}, 1), quit: make(chan struct{}), logf: logf}
	go pc.loop()
	return pc
}

func (pc *pacer) poke() {
	select {
	case pc.wake <- struct{}{}:
	default:
	}
}

// setBitrate follows the stream's ceiling.
func (pc *pacer) setBitrate(bitrate int) {
	pc.mu.Lock()
	pc.bitrate = bitrate
	pc.rateLocked()
	pc.mu.Unlock()
}

// setGentle follows the path the picture takes (see paceFor).
func (pc *pacer) setGentle(on bool) {
	pc.mu.Lock()
	pc.gentle = on
	pc.rateLocked()
	pc.mu.Unlock()
}

// setTwice has every packet go out a second time, right after the batch it
// went out in, at twice the pace (a picture takes as long to send as
// before). For a line that loses packets whatever is sent: with 5% lost, a
// picture of 28 packets arrives whole 24 times in 100; sent twice, 93 times
// (a packet is missing only when both copies are lost). The phone throws a
// second copy away unseen (its SRTP layer takes each packet once), so its
// reports then count only what was lost both times.
func (pc *pacer) setTwice(on bool) {
	pc.mu.Lock()
	pc.twice = on
	pc.rateLocked()
	pc.mu.Unlock()
}

// setDrop throws away this share of the packets instead of sending them
// (each copy by itself), to try out a line that loses packets.
func (pc *pacer) setDrop(share float64) {
	pc.mu.Lock()
	pc.drop = share
	pc.mu.Unlock()
}

func (pc *pacer) rateLocked() {
	pc.rate = paceFor(pc.bitrate, pc.gentle)
	if pc.twice {
		pc.rate *= 2
	}
}

func (pc *pacer) push(p paced) {
	now := time.Now()
	n := len(p.pkt.Payload) + 12
	pc.mu.Lock()
	// Due when the pace has paid for it and for everything ahead of it (a
	// little later than the token bucket lets it go: never late by pacing).
	cost := float64(n)
	if pc.twice {
		cost *= 2
	}
	p.due = now
	if pc.lastDue.After(now) {
		p.due = pc.lastDue
	}
	p.due = p.due.Add(time.Duration(cost / pc.rate * float64(time.Second)))
	pc.lastDue = p.due
	pc.q = append(pc.q, p)
	pc.queued += n
	if late := float64(pc.queued) / pc.rate; late > pc.worst {
		pc.worst = late
	}
	pc.mu.Unlock()
	pc.poke()
}

// paceEpoch is what the time the packet being written was due counts from
// (see noteSending): on the monotonic clock, which setting the wall clock
// does not move, unlike UnixNano.
var paceEpoch = time.Now()

// noteSending notes that the packet due at due is being written (zero:
// none), for late. A packet pushed is due after paceEpoch, never at it.
func (pc *pacer) noteSending(due time.Time) {
	if due.IsZero() {
		pc.sending.Store(0)
		return
	}
	pc.sending.Store(int64(due.Sub(paceEpoch)))
}

// late reports how far behind its pace sending is: how long ago the oldest
// packet not yet written was due (0 when none is overdue). Pacing alone
// keeps it at about nothing; it grows while writes wait (a full TCP
// connection to the relay).
func (pc *pacer) late() time.Duration {
	now := time.Now()
	var d time.Duration
	if ns := pc.sending.Load(); ns != 0 {
		d = now.Sub(paceEpoch) - time.Duration(ns)
	}
	pc.mu.Lock()
	if len(pc.q) > 0 {
		d = max(d, now.Sub(pc.q[0].due))
	}
	pc.mu.Unlock()
	return max(d, 0)
}

// cut takes what has not begun to go out out of the queue: whole frames,
// after the rest of the one going out now. When a key frame is among them
// nothing is cut (keyWaits): it is the fresh start the cut would be waiting
// for. What is cut was numbered last, so the stream takes its sequence
// numbers back and the phone sees no gap. It reports the packets cut, their
// payload bytes and the frames they ended.
func (pc *pacer) cut() (n, bytes, frames int, keyWaits bool) {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	i := 0
	if pc.haveLast && !pc.last.pkt.Marker {
		// A frame is going out: the rest of it goes, too.
		for i < len(pc.q) {
			i++
			if pc.q[i-1].pkt.Marker {
				break
			}
		}
	}
	for _, p := range pc.q[i:] {
		if p.key {
			return 0, 0, 0, true
		}
	}
	for j := i; j < len(pc.q); j++ {
		p := pc.q[j]
		if p.before != nil {
			pc.carry = p.before // the stream has switched tracks: the sender must still follow
		}
		pc.queued -= len(p.pkt.Payload) + 12
		n++
		bytes += len(p.pkt.Payload)
		if p.pkt.Marker {
			frames++
		}
		pc.q[j] = paced{}
	}
	pc.q = pc.q[:i]
	pc.lastDue = time.Time{}
	if i > 0 {
		pc.lastDue = pc.q[i-1].due
	}
	return n, bytes, frames, false
}

// whenEmpty has f run (on the pacer's goroutine, without its lock) the next
// time nothing waits to go out: at once, if nothing does now.
func (pc *pacer) whenEmpty(f func()) {
	pc.mu.Lock()
	pc.onEmpty = f
	pc.mu.Unlock()
	pc.poke()
}

// takeWorst reports how far behind the pacer got at most since the last
// call: the time it needed for what was waiting when a packet came in.
func (pc *pacer) takeWorst() time.Duration {
	pc.mu.Lock()
	defer pc.mu.Unlock()
	w := pc.worst
	pc.worst = 0
	return time.Duration(w * float64(time.Second))
}

func (pc *pacer) stop() { pc.once.Do(func() { close(pc.quit) }) }

func (pc *pacer) send(p paced) {
	if p.before != nil {
		if err := p.before(); err != nil {
			if pc.logf != nil {
				pc.logf("video: switching tracks: %v", err)
			}
			return
		}
	}
	if pc.drops() {
		return
	}
	if pc.wrote != nil {
		pc.wrote(p.pkt.SequenceNumber)
	}
	if p.track == nil {
		return
	}
	if err := p.track.WriteRTP(&p.pkt); err != nil && !pc.warned {
		pc.warned = true
		if pc.logf != nil {
			pc.logf("write rtp: %v", err)
		}
	}
}

// drops says whether a packet is to be thrown away (see setDrop).
func (pc *pacer) drops() bool {
	pc.mu.Lock()
	d := pc.drop
	pc.mu.Unlock()
	return d > 0 && rand.Float64() < d
}

func (pc *pacer) loop() {
	// A token bucket: paceBurst may go out at once after a pause; while
	// packets are waiting, what goes out follows the clock (the time that
	// passed is paid out however late a timer fires, up to paceCatchUp's
	// worth: see there).
	tokens := float64(paceBurst)
	last := time.Now()
	backlog := false
	for {
		pc.mu.Lock()
		if len(pc.q) == 0 {
			pc.q = nil
			backlog = false
			if f := pc.onEmpty; f != nil {
				pc.onEmpty = nil
				pc.mu.Unlock()
				f()
				continue
			}
			wait := time.Hour
			if pc.haveLast && pc.tails < 2 {
				wait = tailFirst
				if pc.tails == 1 {
					wait = tailSecond
				}
				wait -= time.Since(pc.lastAt)
			}
			pc.mu.Unlock()
			t := time.NewTimer(max(wait, 0))
			select {
			case <-pc.quit:
				t.Stop()
				return
			case <-pc.wake:
				t.Stop()
			case <-t.C:
				pc.mu.Lock()
				again, ok := pc.last, pc.haveLast && len(pc.q) == 0
				pc.tails++
				if ok {
					pc.resent++
				}
				pc.mu.Unlock()
				if ok {
					again.before = nil
					pc.send(again)
				}
			}
			continue
		}
		now := time.Now()
		tokens += pc.rate * now.Sub(last).Seconds()
		if !backlog {
			tokens = math.Min(tokens, paceBurst)
		} else {
			tokens = math.Min(tokens, math.Max(paceBurst, pc.rate*paceCatchUp.Seconds()))
		}
		last = now
		var batch []paced
		for len(pc.q) > 0 && (tokens > 0 || pc.queued > paceMaxQueue) {
			p := pc.q[0]
			pc.q[0] = paced{}
			pc.q = pc.q[1:]
			if c := pc.carry; c != nil {
				pc.carry = nil
				b := p.before
				p.before = func() error {
					if err := c(); err != nil {
						return err
					}
					if b != nil {
						return b()
					}
					return nil
				}
			}
			n := len(p.pkt.Payload) + 12
			pc.queued -= n
			tokens -= float64(n)
			if pc.twice {
				tokens -= float64(n)
			}
			batch = append(batch, p)
		}
		rate, more, twice := pc.rate, len(pc.q) > 0, pc.twice
		if twice {
			pc.copies += int64(len(batch))
		}
		if len(batch) > 0 {
			pc.last, pc.lastAt, pc.haveLast, pc.tails = batch[len(batch)-1], now, true, 0
		}
		backlog = more
		pc.mu.Unlock()
		for _, p := range batch {
			pc.noteSending(p.due)
			pc.send(p)
		}
		pc.noteSending(time.Time{})
		if twice {
			for _, p := range batch {
				p.before = nil
				pc.send(p)
			}
		}
		if more {
			// Until the bucket holds a packet's worth again.
			d := time.Duration((1500 - tokens) / rate * float64(time.Second))
			select {
			case <-pc.quit:
				return
			case <-time.After(min(max(d, time.Millisecond), 20*time.Millisecond)):
			}
		}
	}
}
