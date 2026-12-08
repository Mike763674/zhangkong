//go:build windows

package host

import (
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/pion/rtp"
)

// A key frame's worth of packets: the first paceBurst goes out at once, the
// rest at the pace, and the last packet goes out again when nothing follows.
func TestPacerSpreadsABurst(t *testing.T) {
	const n, size = 200, 1188 // 240 KB with headers
	pc := newPacer(16_000_000, false, nil)
	defer pc.stop()
	var mu sync.Mutex
	var at []time.Time
	t0 := time.Now()
	for i := 0; i < n; i++ {
		pc.push(paced{pkt: rtp.Packet{Payload: make([]byte, size)}, before: func() error {
			mu.Lock()
			at = append(at, time.Now())
			mu.Unlock()
			return nil
		}})
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		mu.Lock()
		done := len(at) == n
		mu.Unlock()
		if done || time.Now().After(deadline) {
			break
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(at) != n {
		t.Fatalf("%d of %d packets went out", len(at), n)
	}
	at0 := (paceBurst / (size + 12)) - 2 // packets that fit the burst, with a little slack
	if d := at[at0].Sub(t0); d > 15*time.Millisecond {
		t.Errorf("the first %d packets took %v, want them at once", at0+1, d)
	}
	// 240 KB less the burst, at 2.5 x 16 Mbit/s = 5 MB/s: about 43 ms.
	if d := at[n-1].Sub(t0); d < 30*time.Millisecond || d > 150*time.Millisecond {
		t.Errorf("the burst took %v, want about 43 ms", d)
	}
	for i := 1; i < n; i++ {
		if at[i].Before(at[i-1]) {
			t.Fatalf("packet %d went out before packet %d", i, i-1)
		}
	}
}

// The last packet goes out again when nothing follows it; not while packets
// keep coming. In a synctest bubble: on the machine's own clock, beside
// other test runs, the 16 ms between two packets of the steady stream once
// stretched past tailFirst ("1 packets went out again during a steady
// stream, want 0", once in 60 runs).
func TestPacerSendsTheTailAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pc := newPacer(16_000_000, false, nil)
		defer pc.stop()
		pc.push(paced{pkt: rtp.Packet{Payload: make([]byte, 100)}})
		time.Sleep(tailSecond + 150*time.Millisecond)
		pc.mu.Lock()
		got := pc.resent
		pc.mu.Unlock()
		if got != 2 {
			t.Errorf("the last packet went out again %d times, want 2", got)
		}
		// A steady stream never gets there.
		pc2 := newPacer(16_000_000, false, nil)
		defer pc2.stop()
		for i := 0; i < 20; i++ {
			pc2.push(paced{pkt: rtp.Packet{Payload: make([]byte, 100)}})
			time.Sleep(16 * time.Millisecond)
		}
		pc2.mu.Lock()
		got = pc2.resent
		pc2.mu.Unlock()
		if got != 0 {
			t.Errorf("%d packets went out again during a steady stream, want 0", got)
		}
	})
}

func TestPaceFollowsTheCeiling(t *testing.T) {
	if got := paceFor(40_000_000, false); got != 12_500_000 {
		t.Errorf("pace at 40 Mbit/s = %v bytes/s, want 12.5 MB/s", got)
	}
	if got := paceFor(16_000_000, true); got != 2_500_000 {
		t.Errorf("pace at 16 Mbit/s over the internet = %v bytes/s, want 2.5 MB/s", got)
	}
	if got := paceFor(2_000_000, false); got != paceFloor {
		t.Errorf("pace at 2 Mbit/s = %v bytes/s, want the floor %v", got, float64(paceFloor))
	}
}

// Sent twice, every packet goes out a second time after its batch, and a
// burst takes as long as when sent once.
func TestPacerSendsTwice(t *testing.T) {
	const n, size = 120, 1188
	pc := newPacer(16_000_000, true, nil)
	defer pc.stop()
	var mu sync.Mutex
	seen := map[uint16]int{}
	var last time.Time
	pc.wrote = func(seq uint16) {
		mu.Lock()
		seen[seq]++
		last = time.Now()
		mu.Unlock()
	}
	pc.setTwice(true)
	t0 := time.Now()
	for i := 0; i < n; i++ {
		pc.push(paced{pkt: rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(i)}, Payload: make([]byte, size)}})
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		done := len(seen) == n && seen[uint16(n-1)] >= 2
		mu.Unlock()
		if done {
			break
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	for i := 0; i < n; i++ {
		if c := seen[uint16(i)]; c < 2 || c > 3 { // the last one may go out a third time, as the stream's tail
			t.Fatalf("packet %d went out %d times, want twice", i, c)
		}
	}
	// 144 KB less the burst at 1.25 x 16 Mbit/s = 2.5 MB/s is about 48 ms
	// sent once; twice as much at twice the pace takes the same.
	if d := last.Sub(t0); d < 25*time.Millisecond || d > 160*time.Millisecond {
		t.Errorf("the burst took %v sent twice, want about 50 ms", d)
	}
}

// For tests of a lossy line the pacer throws a share of the packets away.
func TestPacerDrops(t *testing.T) {
	pc := newPacer(40_000_000, false, nil)
	defer pc.stop()
	var mu sync.Mutex
	got := 0
	pc.wrote = func(uint16) {
		mu.Lock()
		got++
		mu.Unlock()
	}
	pc.setDrop(0.5)
	const n = 2000
	for i := 0; i < n; i++ {
		pc.push(paced{pkt: rtp.Packet{Header: rtp.Header{SequenceNumber: uint16(i)}, Payload: make([]byte, 100)}})
	}
	time.Sleep(400 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if got < n*35/100 || got > n*65/100 {
		t.Errorf("%d of %d packets went out with half thrown away", got, n)
	}
}

// A pacer without its goroutine: what is pushed stays queued.
func idlePacer(bitrate int) *pacer {
	return &pacer{rate: paceFor(bitrate, false), bitrate: bitrate, wake: make(chan struct{}, 1), quit: make(chan struct{})}
}

func pacedPkt(seq uint16, marker, key bool) paced {
	return paced{pkt: rtp.Packet{Header: rtp.Header{SequenceNumber: seq, Marker: marker}, Payload: make([]byte, 1000)}, key: key}
}

// Pacing alone never puts sending behind: the packets of a burst are due as
// the pace pays for them. What waits past its time is late.
//
// It runs in a synctest bubble, whose clock stands still while the burst is
// pushed: the first packet is due a millisecond after its push, and on the
// machine's own clock, beside other test runs, pushing the 300 took longer
// than that now and then (6 runs in 3000: "a burst just pushed is 231.9µs
// late").
func TestPacerLate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		pc := idlePacer(3_000_000) // the floor: 1 MB/s
		if got := pc.late(); got != 0 {
			t.Fatalf("an empty pacer is %v late", got)
		}
		for i := 0; i < 300; i++ { // 300 KB, a key frame: 0.3 s at the pace
			pc.push(pacedPkt(uint16(i), i == 299, i == 0))
		}
		if got := pc.late(); got != 0 {
			t.Fatalf("a burst just pushed is %v late", got)
		}
		if d := pc.q[299].due.Sub(pc.q[0].due); d < 250*time.Millisecond || d > 350*time.Millisecond {
			t.Errorf("the last packet of 300 KB is due %v after the first, want about 0.3 s at 1 MB/s", d)
		}
		pc.mu.Lock()
		pc.q[0].due = time.Now().Add(-1500 * time.Millisecond) // writes waited
		pc.mu.Unlock()
		if got := pc.late(); got < 1400*time.Millisecond || got > 2*time.Second {
			t.Errorf("late %v, want about 1.5 s", got)
		}
		// The packet being written counts as well.
		pc2 := idlePacer(3_000_000)
		pc2.noteSending(time.Now().Add(-700 * time.Millisecond))
		if got := pc2.late(); got < 600*time.Millisecond || got > time.Second {
			t.Errorf("late while a write waits: %v, want about 0.7 s", got)
		}
	})
}

// What has not begun to go out is cut, in whole frames; the rest of the
// frame going out stays; nothing is cut while a key frame waits.
func TestPacerCut(t *testing.T) {
	// Nothing sent yet: all of it.
	pc := idlePacer(3_000_000)
	pc.push(pacedPkt(0, false, false))
	pc.push(pacedPkt(1, true, false))
	pc.push(pacedPkt(2, true, false))
	n, bytes, frames, keyWaits := pc.cut()
	if n != 3 || bytes != 3000 || frames != 2 || keyWaits || len(pc.q) != 0 || pc.queued != 0 {
		t.Fatalf("cut %d packets, %d bytes, %d frames (key waits %v), %d left, %d bytes queued", n, bytes, frames, keyWaits, len(pc.q), pc.queued)
	}

	// A frame is going out: its rest goes, what follows is cut.
	pc = idlePacer(3_000_000)
	pc.last, pc.haveLast = pacedPkt(9, false, false), true
	pc.push(pacedPkt(10, false, false))
	pc.push(pacedPkt(11, true, false)) // the end of the frame going out
	pc.push(pacedPkt(12, false, false))
	pc.push(pacedPkt(13, true, false))
	if n, _, frames, _ := pc.cut(); n != 2 || frames != 1 || len(pc.q) != 2 || pc.q[1].pkt.SequenceNumber != 11 {
		t.Fatalf("cut %d packets, %d frames; left %d", n, frames, len(pc.q))
	}
	if !pc.lastDue.Equal(pc.q[1].due) {
		t.Errorf("the next packet would be due after one that was cut")
	}

	// A key frame waits: nothing is cut.
	pc = idlePacer(3_000_000)
	pc.push(pacedPkt(20, true, false))
	pc.push(pacedPkt(21, false, true))
	pc.push(pacedPkt(22, true, false))
	if n, _, _, keyWaits := pc.cut(); n != 0 || !keyWaits || len(pc.q) != 3 {
		t.Fatalf("with a key frame waiting: cut %d (key waits %v), %d left", n, keyWaits, len(pc.q))
	}

	// A track switch that was cut is made before the next packet goes out.
	pc = idlePacer(3_000_000)
	switched := 0
	p := pacedPkt(30, true, false)
	p.before = func() error { switched++; return nil }
	pc.push(p)
	pc.cut()
	if pc.carry == nil {
		t.Fatal("the switch of a packet cut is lost")
	}
}

// The carried switch runs ahead of the next packet sent; whenEmpty runs once
// everything went out.
func TestPacerCarryAndWhenEmpty(t *testing.T) {
	pc := newPacer(40_000_000, false, nil)
	defer pc.stop()
	var mu sync.Mutex
	var order []string
	pc.mu.Lock()
	pc.carry = func() error {
		mu.Lock()
		order = append(order, "switch")
		mu.Unlock()
		return nil
	}
	pc.mu.Unlock()
	pc.wrote = func(seq uint16) {
		mu.Lock()
		order = append(order, "packet")
		mu.Unlock()
	}
	emptied := make(chan struct{})
	pc.whenEmpty(func() { close(emptied) }) // at once: nothing waits
	select {
	case <-emptied:
	case <-time.After(time.Second):
		t.Fatal("whenEmpty did not run on an empty pacer")
	}
	pc.push(pacedPkt(1, true, false))
	deadline := time.Now().Add(time.Second)
	for time.Now().Before(deadline) {
		mu.Lock()
		n := len(order)
		mu.Unlock()
		if n >= 2 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(order) < 2 || order[0] != "switch" || order[1] != "packet" {
		t.Fatalf("%v, want the switch before the packet", order)
	}
}

// Writes that wait (a full TCP connection) do not let everything waiting
// out in one batch afterwards: it stays queued, where it can be cut.
func TestPacerCatchUpIsBounded(t *testing.T) {
	pc := newPacer(3_000_000, false, nil) // 1 MB/s
	defer pc.stop()
	release := make(chan struct{})
	var once sync.Once
	pc.wrote = func(uint16) { once.Do(func() { <-release }) }
	for i := 0; i < 400; i++ { // 400 KB
		pc.push(pacedPkt(uint16(i), i%10 == 9, false))
	}
	time.Sleep(400 * time.Millisecond) // the first write waits all this time
	close(release)
	time.Sleep(20 * time.Millisecond)
	pc.mu.Lock()
	left := len(pc.q)
	pc.mu.Unlock()
	// 400 ms at 1 MB/s would pay for everything (nothing left); at most 50
	// ms of it is paid out (about 300 left; some less if this goroutine
	// wakes late).
	if left < 100 {
		t.Errorf("%d of 400 packets still wait after a write waited 400 ms, want most of them", left)
	}
}
